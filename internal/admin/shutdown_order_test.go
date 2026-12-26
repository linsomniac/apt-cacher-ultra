package admin

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linsomniac/apt-cacher-ultra/internal/config"
)

// Deferred minor F-23: a Shutdown that comes before the refresher starts —
// while Serve's synchronous first refresh still runs — leaves no refresher
// to start, since nothing would ever stop it.
func TestServer_NoRefresherStartsAfterShutdown(t *testing.T) {
	s, ln, c := newAdminServer(t)
	defer func() { _ = c.Close() }()
	defer func() { _ = ln.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	s.startRefresher() // what Serve does once its first refresh returns
	s.mu.Lock()
	started := s.refresherDone != nil
	s.mu.Unlock()
	if started {
		t.Fatal("a refresher started after Shutdown: nothing stops it")
	}
}

// Deferred minor F-23, the whole path: a Serve that comes after Shutdown
// runs its first refresh, starts no refresher and returns nil (its HTTP
// server is closed already).
func TestServer_ServeAfterShutdownStartsNoRefresher(t *testing.T) {
	s, ln, c := newAdminServer(t)
	defer func() { _ = c.Close() }()
	defer func() { _ = ln.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Serve(ln); err != nil {
		t.Fatalf("Serve after Shutdown: %v", err)
	}
	s.mu.Lock()
	started := s.refresherDone != nil
	s.mu.Unlock()
	if started {
		t.Fatal("Serve started a refresher after Shutdown: nothing stops it")
	}
}

func TestServer_ShutdownCancelsInitialRefresh(t *testing.T) {
	s, ln, c := newAdminServer(t, func(cfg *Config) {
		cfg.Admin.GaugeRefresh = config.Duration{Duration: time.Hour}
	})
	abort := make(chan struct{})
	started := make(chan struct{})
	var canceled atomic.Bool
	var exited atomic.Bool
	s.refreshHook = func(ctx context.Context) {
		close(started)
		select {
		case <-ctx.Done():
			canceled.Store(errors.Is(ctx.Err(), context.Canceled))
		case <-abort:
			return
		}
		exited.Store(true)
	}

	served := make(chan struct{})
	var serveErr error
	go func() {
		defer close(served)
		serveErr = s.Serve(ln)
	}()
	t.Cleanup(func() {
		close(abort)
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.Shutdown(cleanupCtx)
		<-served
		_ = c.Close()
	})

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("initial refresh did not start")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown returned error while cancelling initial refresh: %v", err)
	}
	if !canceled.Load() {
		t.Fatal("initial refresh context was not cancelled by Shutdown")
	}
	if !exited.Load() {
		t.Fatal("Shutdown returned before initial refresh finished unwinding")
	}
	select {
	case <-served:
		if serveErr != nil {
			t.Fatalf("Serve returned error: %v", serveErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not exit after Shutdown")
	}
	s.mu.Lock()
	startedRefresher := s.refresherDone != nil
	s.mu.Unlock()
	if startedRefresher {
		t.Fatal("Serve started a refresher after Shutdown cancelled initial refresh")
	}
}

func TestServer_ShutdownCancelsInitialPoolWalk(t *testing.T) {
	s, ln, c := newAdminServer(t, func(cfg *Config) {
		cfg.Admin.GaugeRefresh = config.Duration{Duration: time.Hour}
	})
	if err := os.WriteFile(filepath.Join(c.Dir(), "pool", "blob"), []byte("payload"), 0o600); err != nil {
		t.Fatalf("seed pool file: %v", err)
	}

	abort := make(chan struct{})
	walkStarted := make(chan struct{})
	walkDone := make(chan struct{})
	var walkCanceled atomic.Bool
	s.poolWalkFn = func(ctx context.Context) {
		defer close(walkDone)
		close(walkStarted)
		select {
		case <-ctx.Done():
			walkCanceled.Store(errors.Is(ctx.Err(), context.Canceled))
		case <-abort:
			return
		}
		// Exercise the real filepath.Walk cancellation path with the cancelled ctx.
		s.runPoolWalk(ctx)
	}

	served := make(chan struct{})
	var serveErr error
	go func() {
		defer close(served)
		serveErr = s.Serve(ln)
	}()
	t.Cleanup(func() {
		close(abort)
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.Shutdown(cleanupCtx)
		<-served
		_ = c.Close()
	})

	select {
	case <-walkStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("initial pool walk did not start")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown returned error while cancelling initial pool walk: %v", err)
	}
	if !walkCanceled.Load() {
		t.Fatal("initial pool walk context was not cancelled by Shutdown")
	}
	select {
	case <-walkDone:
	default:
		t.Fatal("Shutdown returned before initial pool walk goroutine exited")
	}
	select {
	case <-served:
		if serveErr != nil {
			t.Fatalf("Serve returned error: %v", serveErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not exit after Shutdown")
	}
}

func TestServer_ShutdownForceClosesStalledHTTPAndDrainsWorkers(t *testing.T) {
	s, ln, c := newAdminServer(t, func(cfg *Config) {
		cfg.Admin.GaugeRefresh = config.Duration{Duration: 5 * time.Millisecond}
	})
	abort := make(chan struct{})
	walkStarted := make(chan struct{})
	refresherStarted := make(chan struct{})
	reqEntered := make(chan struct{})
	httpForceClosed := make(chan struct{})
	var walkDrained, refresherDrained atomic.Bool
	var refreshCalls atomic.Int32

	s.refreshHook = func(ctx context.Context) {
		if refreshCalls.Add(1) != 2 {
			return
		}
		close(refresherStarted)
		select {
		case <-ctx.Done():
		case <-abort:
			return
		}
		// Gate exit on httpForceClosed so draining can only complete AFTER
		// server.Shutdown timed out and called server.Close().
		select {
		case <-httpForceClosed:
		case <-abort:
			return
		}
		refresherDrained.Store(true)
	}
	s.poolWalkFn = func(ctx context.Context) {
		close(walkStarted)
		select {
		case <-ctx.Done():
		case <-abort:
			return
		}
		select {
		case <-httpForceClosed:
		case <-abort:
			return
		}
		walkDrained.Store(true)
	}

	inner := s.server.Handler
	s.server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stalled" {
			close(reqEntered)
			_, _ = io.ReadAll(r.Body)
			close(httpForceClosed)
			return
		}
		inner.ServeHTTP(w, r)
	})

	served := make(chan struct{})
	var serveErr error
	go func() {
		defer close(served)
		serveErr = s.Serve(ln)
	}()
	t.Cleanup(func() {
		close(abort)
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.Shutdown(cleanupCtx)
		<-served
		_ = c.Close()
	})

	select {
	case <-walkStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("pool walk did not start")
	}
	select {
	case <-refresherStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("periodic refresher did not enter refresh")
	}

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial admin: %v", err)
	}
	defer func() { _ = conn.Close() }()
	req := "POST /stalled HTTP/1.1\r\nHost: " + ln.Addr().String() + "\r\nContent-Length: 100\r\n\r\nx"
	if _, err := conn.Write([]byte(req)); err != nil {
		t.Fatalf("write stalled request: %v", err)
	}
	select {
	case <-reqEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("stalled request never entered handler")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err = s.Shutdown(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown err = %v, want context.DeadlineExceeded", err)
	}
	select {
	case <-httpForceClosed:
	default:
		t.Fatal("Shutdown did not force-close stalled HTTP connection on timeout")
	}
	if !refresherDrained.Load() {
		t.Fatal("Shutdown returned before refresher goroutine drained")
	}
	if !walkDrained.Load() {
		t.Fatal("Shutdown returned before pool walk goroutine drained")
	}
	s.mu.Lock()
	doneCh := s.refresherDone
	s.mu.Unlock()
	select {
	case <-doneCh:
	default:
		t.Fatal("refresherDone was not closed before Shutdown returned")
	}
	select {
	case <-served:
		if serveErr != nil {
			t.Fatalf("Serve returned error: %v", serveErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not exit after Shutdown")
	}
}

func TestServer_ShutdownForceCloseCancelsHandlerContext(t *testing.T) {
	s, ln, c := newAdminServer(t, func(cfg *Config) {
		cfg.Admin.GaugeRefresh = config.Duration{Duration: time.Hour}
	})
	abort := make(chan struct{})
	reqEntered := make(chan struct{})
	ctxCanceled := make(chan struct{})
	inner := s.server.Handler
	s.server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/blocked-ctx" {
			close(reqEntered)
			select {
			case <-r.Context().Done():
				close(ctxCanceled)
			case <-abort:
			}
			return
		}
		inner.ServeHTTP(w, r)
	})

	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = s.Serve(ln)
	}()
	t.Cleanup(func() {
		close(abort)
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.Shutdown(cleanupCtx)
		<-served
		_ = c.Close()
	})

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial admin: %v", err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.Write([]byte("GET /blocked-ctx HTTP/1.1\r\nHost: " + ln.Addr().String() + "\r\n\r\n")); err != nil {
		t.Fatalf("write request: %v", err)
	}
	select {
	case <-reqEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("request never entered handler")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err = s.Shutdown(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown err = %v, want context.DeadlineExceeded", err)
	}
	select {
	case <-ctxCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("handler request context was not cancelled after Shutdown force-close")
	}
}
