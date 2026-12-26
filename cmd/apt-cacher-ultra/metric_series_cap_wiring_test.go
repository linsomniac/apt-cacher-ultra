package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/linsomniac/apt-cacher-ultra/internal/config"
	"github.com/linsomniac/apt-cacher-ultra/internal/metrics"
)

// TestServeListeners_AppliesMetricSeriesCapToDefaultRegistry proves that
// startup wiring propagates cfg.Admin.MetricSeriesCap to metrics already
// registered on metrics.Default (as all package-global proxy/fetch/freshness/
// GC/MITM metrics are at init time), both when lowering below and raising
// above metrics.DefaultMaxSeries, while leaving explicitly uncapped (cap=0)
// metrics untouched.
//
// Mutates package-level shutdownTimeout, slog.Default, and metrics.Default
// caps, so NOT t.Parallel; t.Cleanup restores all three after serveListeners
// exits.
func TestServeListeners_AppliesMetricSeriesCapToDefaultRegistry(t *testing.T) {
	oldTimeout := shutdownTimeout
	shutdownTimeout = 500 * time.Millisecond
	t.Cleanup(func() { shutdownTimeout = oldTimeout })

	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	startDaemon := func(t *testing.T, capLimit int) string {
		t.Helper()
		cfg := minimalCfg(t.TempDir(), nil)
		cfg.Admin = config.AdminConfig{
			Enabled:         true,
			GaugeRefresh:    config.Duration{Duration: time.Hour},
			ReadTimeout:     config.Duration{Duration: 5 * time.Second},
			IdleTimeout:     config.Duration{Duration: 30 * time.Second},
			MetricSeriesCap: capLimit,
		}
		cacheLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		adminLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			_ = cacheLn.Close()
			t.Fatal(err)
		}
		cfg.Admin.Listen = adminLn.Addr().String()

		ctx, cancel := context.WithCancel(context.Background())
		serveDone := make(chan error, 1)
		go func() {
			serveDone <- serveListeners(ctx, cfg, silentBuildLogger(), cacheLn, nil, adminLn, nil)
		}()
		t.Cleanup(func() {
			cancel()
			select {
			case err := <-serveDone:
				if err != nil {
					t.Errorf("serveListeners: %v", err)
				}
			case <-time.After(15 * time.Second):
				t.Errorf("serveListeners did not return on cleanup")
			}
		})

		// Probe /healthz (which bypasses the proxy handler) so readiness
		// polling does not touch acu_requests_total while the cap is lowered.
		waitUsageReady(t, cacheLn.Addr().String())
		return cfg.Admin.Listen
	}

	t.Run("lower_below_default", func(t *testing.T) {
		preMetrics := metrics.Default.SnapshotNamesForTest()
		t.Cleanup(func() {
			metrics.Default.UnregisterAddedSinceForTest(preMetrics)
			metrics.Default.SetSeriesCap(metrics.DefaultMaxSeries)
		})

		cappedCounter := metrics.NewCounterWithCap(
			"acu_test_cap_wiring_lower_counter_total", "test", metrics.DefaultMaxSeries, "k")
		cappedHist := metrics.NewHistogramWithCap(
			"acu_test_cap_wiring_lower_hist_seconds", "test", []float64{1.0}, metrics.DefaultMaxSeries, "k")
		cappedGauge := metrics.NewGaugeWithCap(
			"acu_test_cap_wiring_lower_gauge", "test", metrics.DefaultMaxSeries, "k")
		uncappedCounter := metrics.NewCounterWithCap(
			"acu_test_cap_wiring_lower_uncapped_total", "test", 0, "k")

		adminAddr := startDaemon(t, 2)

		for _, k := range []string{"a", "b", "c"} {
			cappedCounter.Inc(k)
			cappedHist.Observe(0.5, k)
			cappedGauge.Set(1, k)
			uncappedCounter.Inc(k)
		}

		resp, err := (&http.Client{Timeout: 5 * time.Second}).Get("http://" + adminAddr + "/metrics")
		if err != nil {
			t.Fatalf("GET /metrics: %v", err)
		}
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			t.Fatalf("read /metrics: %v", readErr)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /metrics status=%d", resp.StatusCode)
		}
		got := string(body)

		for _, kept := range []string{
			`acu_test_cap_wiring_lower_counter_total{k="a"} 1`,
			`acu_test_cap_wiring_lower_counter_total{k="b"} 1`,
			`acu_test_cap_wiring_lower_hist_seconds_count{k="b"} 1`,
			`acu_test_cap_wiring_lower_gauge{k="b"} 1`,
			`acu_test_cap_wiring_lower_uncapped_total{k="c"} 1`,
		} {
			if !strings.Contains(got, kept) {
				t.Errorf("expected %q in /metrics output", kept)
			}
		}
		for _, dropped := range []string{
			`acu_test_cap_wiring_lower_counter_total{k="c"}`,
			`acu_test_cap_wiring_lower_hist_seconds_count{k="c"}`,
			`acu_test_cap_wiring_lower_gauge{k="c"}`,
		} {
			if strings.Contains(got, dropped) {
				t.Errorf("expected %q dropped under admin.metric_series_cap=2", dropped)
			}
		}
	})

	t.Run("raise_above_default", func(t *testing.T) {
		preMetrics := metrics.Default.SnapshotNamesForTest()
		t.Cleanup(func() {
			metrics.Default.UnregisterAddedSinceForTest(preMetrics)
			metrics.Default.SetSeriesCap(metrics.DefaultMaxSeries)
		})

		const raisedCap = metrics.DefaultMaxSeries + 5
		cappedCounter := metrics.NewCounterWithCap(
			"acu_test_cap_wiring_raise_counter_total", "test", metrics.DefaultMaxSeries, "k")

		startDaemon(t, raisedCap)

		for i := 0; i < raisedCap+2; i++ {
			cappedCounter.Inc(strconv.Itoa(i))
		}

		var buf bytes.Buffer
		metrics.Default.Render(&buf)
		got := buf.String()

		if count := strings.Count(got, `acu_test_cap_wiring_raise_counter_total{k=`); count != raisedCap {
			t.Errorf("got %d series under admin.metric_series_cap=%d, want %d", count, raisedCap, raisedCap)
		}
	})
}
