package main

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/linsomniac/apt-cacher-ultra/internal/config"
	"github.com/linsomniac/apt-cacher-ultra/internal/metrics"
	"github.com/linsomniac/apt-cacher-ultra/internal/simtest"
)

// Deferred minor B-64: a shutdown that waits on a running adoption commit
// says so once the wait outlasts the notice delay, and still returns
// exactly when the drain ends. (Moved from flip_wiring_test.go: deferred
// minor C-34.)
func TestWaitAdoptionDrain_ExplainsASlowDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := &syncLogBuffer{}
		logger := slog.New(slog.NewJSONHandler(logs, nil))
		start := time.Now()
		waitAdoptionDrain(func() { time.Sleep(time.Second) }, adoptionDrainNotice, logger)
		if strings.Contains(logs.String(), "shutdown_waiting_for_adoptions") {
			t.Fatalf("a 1s drain was logged:\n%s", logs.String())
		}
		waitAdoptionDrain(func() { time.Sleep(time.Minute) }, adoptionDrainNotice, logger)
		if n := strings.Count(logs.String(), `"msg":"shutdown_waiting_for_adoptions"`); n != 1 {
			t.Fatalf("a 1m drain logged %d notices, want 1:\n%s", n, logs.String())
		}
		if d := time.Since(start); d != time.Second+time.Minute {
			t.Fatalf("waitAdoptionDrain returned after %v in all, want when the drains ended (1m1s)", d)
		}
	})
}

// Deferred minor C-30: a panicking drain wait is logged with its stack,
// and the shutdown carries on.
func TestWaitAdoptionDrain_LogsAPanicWithItsStack(t *testing.T) {
	logs := &syncLogBuffer{}
	waitAdoptionDrain(func() { panic("drain bug") }, time.Hour, slog.New(slog.NewJSONHandler(logs, nil)))
	out := logs.String()
	if !strings.Contains(out, `"msg":"shutdown_wait_panicked"`) || !strings.Contains(out, `"panic":"drain bug"`) ||
		!strings.Contains(out, `"stack":"goroutine`) {
		t.Fatalf("panic log = %s; want the panic and its stack", out)
	}
}

// Deferred minor C-28: the daemon starts and stops with adoption on and
// the flip barrier enabled (the gate closes at the signal, before the
// listeners drain). No daemon test reaches a flip in the barrier.
func TestServeListeners_ShutsDownWithTheBarrierOn(t *testing.T) {
	withKeyringDirs(t, []string{t.TempDir()})
	cfg := newAdoptionEnabledCfg(t, false)
	cfg.Adoption.FlipQuietPeriod.Duration = 10 * time.Second
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serveListeners(ctx, cfg, silentBuildLogger(), ln, nil, nil, nil) }()
	waitServing(t, ln.Addr().String(), cancel, done)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serveListeners: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the daemon did not stop within 15s with the barrier on")
	}
}

// TestServeListeners_StalledAdminDoesNotStarveProxyDrain proves that a stalled
// admin HTTP request is bounded by adminShutdownTimeout and force-closed rather
// than burning the entire shutdownTimeout budget and starving proxy drain.
//
// Mutates package-level shutdownTimeout and adminShutdownTimeout, so NOT t.Parallel.
func TestServeListeners_StalledAdminDoesNotStarveProxyDrain(t *testing.T) {
	oldShutdown := shutdownTimeout
	oldAdminShutdown := adminShutdownTimeout
	shutdownTimeout = 2 * time.Second
	adminShutdownTimeout = 150 * time.Millisecond
	t.Cleanup(func() {
		shutdownTimeout = oldShutdown
		adminShutdownTimeout = oldAdminShutdown
	})

	preMetrics := metrics.Default.SnapshotNamesForTest()

	entered := make(chan struct{})
	released := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	releaseUpstream := func() { releaseOnce.Do(func() { close(released) }) }
	defer releaseUpstream()
	wantBody := string(simtest.ClearsignedFixture("Package: drained\nVersion: 1.0\n"))

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		enterOnce.Do(func() { close(entered) })
		<-released
		_, _ = io.WriteString(w, wantBody)
	}))
	defer upstream.Close()

	cfg := minimalCfg(t.TempDir(), []config.MirrorRule{
		{Prefix: "/ubuntu", Upstream: upstream.URL + "/"},
	})
	cfg.Admin = config.AdminConfig{
		Enabled:         true,
		GaugeRefresh:    config.Duration{Duration: 50 * time.Millisecond},
		ReadTimeout:     config.Duration{Duration: 5 * time.Second},
		IdleTimeout:     config.Duration{Duration: 30 * time.Second},
		MetricSeriesCap: 1024,
	}

	cacheLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen cache: %v", err)
	}
	cacheAddr := cacheLn.Addr().String()
	adminLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = cacheLn.Close()
		t.Fatalf("listen admin: %v", err)
	}
	adminAddr := adminLn.Addr().String()
	cfg.Admin.Listen = adminAddr

	ctx, cancel := context.WithCancel(context.Background())
	serveDone := make(chan struct{})
	var serveErr error
	go func() {
		defer close(serveDone)
		serveErr = serveListeners(ctx, cfg, newTestLogger(), cacheLn, nil, adminLn, nil)
	}()
	t.Cleanup(func() {
		releaseUpstream()
		cancel()
		select {
		case <-serveDone:
		case <-time.After(15 * time.Second):
			t.Errorf("serveListeners did not return on cleanup")
		}
		metrics.Default.UnregisterAddedSinceForTest(preMetrics)
	})

	if err := waitForDaemonReady(t, cacheAddr, 10*time.Second); err != nil {
		t.Fatalf("proxy listener never became ready: %v", err)
	}
	// Confirm admin listener is serving before stalling a request on it.
	adminReadyDeadline := time.Now().Add(10 * time.Second)
	for {
		resp, err := http.Get("http://" + adminAddr + "/healthz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(adminReadyDeadline) {
			t.Fatalf("admin listener never became ready: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Open a stalled POST /reconcile on the admin listener using Expect: 100-continue.
	// Reading "100 Continue" proves handleReconcile passed its guards and is
	// blocked inside r.ParseForm() reading r.Body.
	adminConn, err := net.Dial("tcp", adminAddr)
	if err != nil {
		t.Fatalf("dial admin: %v", err)
	}
	defer func() { _ = adminConn.Close() }()
	stalledReq := "POST /reconcile HTTP/1.1\r\n" +
		"Host: " + adminAddr + "\r\n" +
		"X-ACU-Admin: 1\r\n" +
		"Content-Type: application/x-www-form-urlencoded\r\n" +
		"Content-Length: 100\r\n" +
		"Expect: 100-continue\r\n\r\n"
	if _, err := adminConn.Write([]byte(stalledReq)); err != nil {
		t.Fatalf("write stalled admin request: %v", err)
	}
	_ = adminConn.SetReadDeadline(time.Now().Add(5 * time.Second))
	br := bufio.NewReader(adminConn)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read 100 Continue from admin: %v", err)
	}
	if !strings.Contains(statusLine, "100 Continue") {
		t.Fatalf("expected 100 Continue from admin, got %q", statusLine)
	}
	// Drain the blank line terminating the 100 Continue interim response.
	if _, err := br.ReadString('\n'); err != nil {
		t.Fatalf("read 100 Continue terminator: %v", err)
	}
	_ = adminConn.SetReadDeadline(time.Time{})

	adminClosed := make(chan struct{})
	go func() {
		defer close(adminClosed)
		_, _ = br.ReadByte()
	}()

	// Start an in-flight proxy request that will stay pending until after the
	// stalled admin shutdown times out and force-closes.
	type proxyResult struct {
		status int
		body   string
		err    error
	}
	respCh := make(chan proxyResult, 1)
	go func() {
		client := &http.Client{Timeout: 10 * time.Second}
		resp, err := client.Get("http://" + cacheAddr + "/ubuntu/dists/noble/InRelease")
		if err != nil {
			respCh <- proxyResult{err: err}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		respCh <- proxyResult{status: resp.StatusCode, body: string(b)}
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream never saw the in-flight proxy request")
	}

	shutdownStart := time.Now()
	cancel()

	// The stalled admin connection must be force-closed shortly after
	// adminShutdownTimeout (150ms), leaving ample shutdownTimeout (2s) for
	// plainSrv.Shutdown to drain the in-flight proxy request.
	select {
	case <-adminClosed:
	case <-time.After(shutdownTimeout - 500*time.Millisecond):
		t.Fatalf("stalled admin connection was not force-closed within bounded sub-budget (elapsed=%v)", time.Since(shutdownStart))
	}

	// Now release the upstream; plainSrv.Shutdown must still be draining
	// gracefully and deliver the complete 200 response to the proxy client.
	releaseUpstream()

	select {
	case got := <-respCh:
		if got.err != nil {
			t.Fatalf("proxy client failed during graceful drain after stalled admin timeout: %v", got.err)
		}
		if got.status != http.StatusOK || got.body != wantBody {
			t.Fatalf("proxy client got status=%d body=%q; want 200 %q", got.status, got.body, wantBody)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("proxy client never received response during graceful drain")
	}

	select {
	case <-serveDone:
		if serveErr != nil {
			t.Fatalf("serveListeners: %v", serveErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serveListeners did not exit after proxy drained")
	}
}
