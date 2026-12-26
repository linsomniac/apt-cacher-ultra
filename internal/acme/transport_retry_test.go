package acme

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linsomniac/apt-cacher-ultra/internal/testutil/fakeacme"
)

func TestHugeRetryAfterPreventsInAttemptOrderRetries(t *testing.T) {
	srv := fakeacme.New(t)
	m, _ := testManager(t, srv)
	base := m.cfg.Transport
	var orders atomic.Int64
	m.cfg.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/order" {
			orders.Add(1)
			return &http.Response{StatusCode: http.StatusTooManyRequests,
				Header: http.Header{"Retry-After": []string{"18446744073709551615"}, "Content-Type": []string{"application/problem+json"}},
				Body:   io.NopCloser(strings.NewReader(`{"type":"urn:ietf:params:acme:error:rateLimited"}`)), Request: r}, nil
		}
		return base.RoundTrip(r)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2200*time.Millisecond)
	defer cancel()
	if err := m.EnsureCertificate(ctx); err == nil {
		t.Fatal("rate limit ignored")
	}
	if orders.Load() != 1 {
		t.Fatalf("made %d order requests despite authority cooldown", orders.Load())
	}
	if m.retry.Next.Year() != 9999 {
		t.Fatalf("lost durable authority cooldown: %v", m.retry.Next)
	}
}

func TestHugeRetryAfterPreventsEarlyOrderPolling(t *testing.T) {
	srv := fakeacme.New(t, fakeacme.WithOrderReadyAfterPolls(1))
	m, _ := testManager(t, srv)
	base := m.cfg.Transport
	var polls atomic.Int64
	m.cfg.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		resp, err := base.RoundTrip(r)
		if err == nil && strings.HasPrefix(r.URL.Path, "/order/") {
			polls.Add(1)
			resp.Header.Set("Retry-After", "18446744073709551615")
		}
		return resp, err
	})
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	if err := m.EnsureCertificate(ctx); err == nil {
		t.Fatal("completed order before polling cooldown")
	}
	if polls.Load() != 1 || srv.IssueCount() != 0 {
		t.Fatalf("polled before Retry-After: polls=%d issued=%d", polls.Load(), srv.IssueCount())
	}
}

func TestBadNonceRecoveryAndAsynchronousOrderPolling(t *testing.T) {
	srv := fakeacme.New(t, fakeacme.WithOrderReadyAfterPolls(1))
	m, _ := testManager(t, srv)
	base := m.cfg.Transport
	var orders, polls atomic.Int64
	m.cfg.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/order" && orders.Add(1) == 1 {
			return &http.Response{StatusCode: http.StatusBadRequest,
				Header: http.Header{"Content-Type": []string{"application/problem+json"}},
				Body:   io.NopCloser(strings.NewReader(`{"type":"urn:ietf:params:acme:error:badNonce"}`)), Request: r}, nil
		}
		resp, err := base.RoundTrip(r)
		if err == nil && strings.HasPrefix(r.URL.Path, "/order/") {
			polls.Add(1)
			resp.Header.Set("Retry-After", "1")
		}
		return resp, err
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := m.EnsureCertificate(ctx); err != nil {
		t.Fatal(err)
	}
	if orders.Load() != 2 || polls.Load() < 2 || srv.IssueCount() != 1 {
		t.Fatalf("recovery failed: orders=%d polls=%d issued=%d", orders.Load(), polls.Load(), srv.IssueCount())
	}
}

type trackingDNS struct {
	closed atomic.Bool
}

func (p *trackingDNS) Present(context.Context, string, string, string) error { return nil }
func (p *trackingDNS) Wait(context.Context, string, string, string) error    { return nil }
func (p *trackingDNS) CleanUp(context.Context, string, string, string) error { return nil }
func (p *trackingDNS) Close()                                                { p.closed.Store(true) }

func TestRateLimitFailsFastWithoutSleepingOrDuplicateOrders(t *testing.T) {
	for _, tt := range []struct {
		name        string
		useDNS      bool
		status      int
		retryAfter  string
		body        string
		wantProblem string
		minCooldown time.Duration
		maxCooldown time.Duration
	}{
		{
			name:        "http-01 429 Retry-After 3600",
			status:      http.StatusTooManyRequests,
			retryAfter:  "3600",
			body:        `{"type":"urn:ietf:params:acme:error:rateLimited"}`,
			wantProblem: "rate_limited",
			minCooldown: 3595 * time.Second,
			maxCooldown: 3605 * time.Second,
		},
		{
			name:        "dns-01 429 Retry-After 1800",
			useDNS:      true,
			status:      http.StatusTooManyRequests,
			retryAfter:  "1800",
			body:        `{"type":"urn:ietf:params:acme:error:rateLimited"}`,
			wantProblem: "rate_limited",
			minCooldown: 1795 * time.Second,
			maxCooldown: 1805 * time.Second,
		},
		{
			name:        "http-01 503 long Retry-After",
			status:      http.StatusServiceUnavailable,
			retryAfter:  "3600",
			body:        `{"type":"urn:ietf:params:acme:error:serverInternal"}`,
			wantProblem: "issuance_failed",
			minCooldown: 3595 * time.Second,
			maxCooldown: 3605 * time.Second,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := fakeacme.New(t)
			m, _ := testManager(t, srv)
			var dns *trackingDNS
			if tt.useDNS {
				dns = &trackingDNS{}
				m.cfg.Challenge = nil
				m.cfg.DNSProviderName = "test"
				m.cfg.DNSFactory = func(context.Context) (DNSProvider, error) { return dns, nil }
			}
			base := m.cfg.Transport
			var orders atomic.Int64
			m.cfg.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/order" {
					orders.Add(1)
					return &http.Response{
						StatusCode: tt.status,
						Header:     http.Header{"Retry-After": []string{tt.retryAfter}, "Content-Type": []string{"application/problem+json"}},
						Body:       io.NopCloser(strings.NewReader(tt.body)),
						Request:    r,
					}, nil
				}
				return base.RoundTrip(r)
			})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			start := time.Now()
			err := m.EnsureCertificate(ctx)
			elapsed := time.Since(start)
			if err == nil || err.Error() != "acme: "+tt.wantProblem {
				t.Fatalf("EnsureCertificate() = %v, want %q", err, "acme: "+tt.wantProblem)
			}
			if ctx.Err() != nil {
				t.Fatalf("attempt waited until context expired: %v", ctx.Err())
			}
			if elapsed >= time.Second {
				t.Fatalf("attempt slept instead of failing fast: elapsed=%v", elapsed)
			}
			if orders.Load() != 1 {
				t.Fatalf("made %d order requests, want 1", orders.Load())
			}
			if dns != nil && !dns.closed.Load() {
				t.Fatal("DNS provider was not closed promptly")
			}
			if got := m.Snapshot().Error; got != tt.wantProblem {
				t.Fatalf("Snapshot().Error = %q, want %q", got, tt.wantProblem)
			}
			var disk retryRecord
			if err := m.store.read(m.store.retryName, &disk); err != nil {
				t.Fatal(err)
			}
			if disk.Next.Before(start.Add(tt.minCooldown)) || disk.Next.After(time.Now().Add(tt.maxCooldown)) {
				t.Fatalf("persisted retry.Next = %v, want within [%v, %v] of attempt", disk.Next, tt.minCooldown, tt.maxCooldown)
			}
		})
	}
}

func TestTransient500RetriesBrieflyAndCapsPersistentFailure(t *testing.T) {
	t.Run("transient 500 recovers", func(t *testing.T) {
		srv := fakeacme.New(t)
		m, _ := testManager(t, srv)
		base := m.cfg.Transport
		var orders atomic.Int64
		m.cfg.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/order" && orders.Add(1) <= 2 {
				return &http.Response{
					StatusCode: http.StatusInternalServerError,
					Header:     http.Header{"Content-Type": []string{"application/problem+json"}},
					Body:       io.NopCloser(strings.NewReader(`{"type":"urn:ietf:params:acme:error:serverInternal"}`)),
					Request:    r,
				}, nil
			}
			return base.RoundTrip(r)
		})
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := m.EnsureCertificate(ctx); err != nil {
			t.Fatal(err)
		}
		if orders.Load() != 3 || srv.IssueCount() != 1 {
			t.Fatalf("transient 500 recovery failed: orders=%d issued=%d", orders.Load(), srv.IssueCount())
		}
	})

	t.Run("persistent 500 stops at retry cap", func(t *testing.T) {
		srv := fakeacme.New(t)
		m, _ := testManager(t, srv)
		base := m.cfg.Transport
		var orders atomic.Int64
		m.cfg.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/order" {
				orders.Add(1)
				return &http.Response{
					StatusCode: http.StatusInternalServerError,
					Header:     http.Header{"Content-Type": []string{"application/problem+json"}},
					Body:       io.NopCloser(strings.NewReader(`{"type":"urn:ietf:params:acme:error:serverInternal"}`)),
					Request:    r,
				}, nil
			}
			return base.RoundTrip(r)
		})
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err := m.EnsureCertificate(ctx)
		if err == nil || err.Error() != "acme: issuance_failed" {
			t.Fatalf("EnsureCertificate() = %v, want %q", err, "acme: issuance_failed")
		}
		if ctx.Err() != nil {
			t.Fatalf("persistent 500 waited until context expired: %v", ctx.Err())
		}
		if want := int64(maxInAttemptRetries + 1); orders.Load() != want {
			t.Fatalf("made %d order requests, want %d", orders.Load(), want)
		}
	})
}

func TestRetryBackoffPolicyAndClockInjection(t *testing.T) {
	fakeNow := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	nowFn := func() time.Time { return fakeNow }
	m := &Manager{cfg: Config{Now: nowFn}}

	// 429 always stops in-attempt retries regardless of Retry-After.
	for _, ra := range []string{"", "1", "3600"} {
		res := &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{}}
		if ra != "" {
			res.Header.Set("Retry-After", ra)
		}
		if d := m.retryBackoff(1, nil, res); d != 0 {
			t.Fatalf("429 Retry-After=%q returned %v, want 0", ra, d)
		}
	}

	// Retry count cap stops retries once n > maxInAttemptRetries.
	plain500 := &http.Response{StatusCode: http.StatusInternalServerError, Header: http.Header{}}
	for n := 1; n <= maxInAttemptRetries; n++ {
		d := m.retryBackoff(n, nil, plain500)
		wantMin := (250 * time.Millisecond) << uint(n-1)
		wantMax := wantMin + 250*time.Millisecond
		if d < wantMin || d > wantMax {
			t.Fatalf("n=%d backoff=%v, want within [%v, %v]", n, d, wantMin, wantMax)
		}
	}
	if d := m.retryBackoff(maxInAttemptRetries+1, nil, plain500); d != 0 {
		t.Fatalf("n=%d backoff=%v, want 0", maxInAttemptRetries+1, d)
	}
	if d := m.retryBackoff(1, nil, nil); d != 0 {
		t.Fatalf("nil response backoff=%v, want 0", d)
	}

	// authorityTransport rewrites integer Retry-After using the injected clock
	// so retryBackoff interprets short vs capped Retry-After deterministically.
	for _, tt := range []struct {
		header     string
		wantHeader string
		wantMin    time.Duration
		wantMax    time.Duration
	}{
		{"5", fakeNow.Add(5 * time.Second).UTC().Format(http.TimeFormat), 5 * time.Second, 5*time.Second + 250*time.Millisecond},
		{"15", fakeNow.Add(15 * time.Second).UTC().Format(http.TimeFormat), 15 * time.Second, 15 * time.Second},
		{"16", fakeNow.Add(16 * time.Second).UTC().Format(http.TimeFormat), 0, 0},
		{"3600", fakeNow.Add(3600 * time.Second).UTC().Format(http.TimeFormat), 0, 0},
		{"18446744073709551615", time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC).Format(http.TimeFormat), 0, 0},
	} {
		base := roundTrip(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Header:     http.Header{"Retry-After": []string{tt.header}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    r,
			}, nil
		})
		client := newHTTPClient("https://ca.example/directory", base, nowFn, nil)
		resp, err := client.Get("https://ca.example/order")
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if got := resp.Header.Get("Retry-After"); got != tt.wantHeader {
			t.Fatalf("503 Retry-After=%q rewritten to %q, want %q", tt.header, got, tt.wantHeader)
		}
		d := m.retryBackoff(1, nil, resp)
		if d < tt.wantMin || d > tt.wantMax {
			t.Fatalf("503 Retry-After=%q (rewritten=%q) backoff=%v, want within [%v, %v]", tt.header, resp.Header.Get("Retry-After"), d, tt.wantMin, tt.wantMax)
		}
	}
}
