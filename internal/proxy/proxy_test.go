package proxy

import (
	"errors"
	"strings"
	"testing"

	"github.com/linsomniac/apt-cacher-ultra/internal/config"
)

// newTestParser builds a Parser with no user remap rules and no mirrors,
// exercising only the built-in Remap defaults. It is the right starting
// point for any Parse-level test that does not specifically test config.
func newTestParser(t *testing.T) *Parser {
	t.Helper()
	p, err := New(nil, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p
}

func TestParse_EmptyURI(t *testing.T) {
	p := newTestParser(t)
	if _, err := p.Parse("", ""); !errors.Is(err, ErrEmptyURI) {
		t.Fatalf("want ErrEmptyURI, got %v", err)
	}
}

func TestParse_ProxyMode_Basic(t *testing.T) {
	p := newTestParser(t)
	r, err := p.Parse("http://archive.ubuntu.com/ubuntu/dists/noble/InRelease", "archive.ubuntu.com")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if r.Mode != ModeProxy {
		t.Errorf("Mode: got %s, want proxy", r.Mode)
	}
	if r.CanonicalScheme != "http" || r.CanonicalHost != "archive.ubuntu.com" {
		t.Errorf("canonical: got (%s, %s)", r.CanonicalScheme, r.CanonicalHost)
	}
	if r.Path != "/ubuntu/dists/noble/InRelease" {
		t.Errorf("path: %q", r.Path)
	}
	if r.UpstreamURL != "http://archive.ubuntu.com/ubuntu/dists/noble/InRelease" {
		t.Errorf("upstream: %q", r.UpstreamURL)
	}
	if !r.IsMetadata {
		t.Errorf("IsMetadata: want true (InRelease)")
	}
	if r.SuitePath != "/ubuntu/dists/noble" {
		t.Errorf("SuitePath: %q", r.SuitePath)
	}
}

func TestParse_ProxyMode_GeoRemap(t *testing.T) {
	p := newTestParser(t)
	r, err := p.Parse("http://us.archive.ubuntu.com/ubuntu/dists/noble/InRelease", "us.archive.ubuntu.com")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if r.CanonicalHost != "archive.ubuntu.com" {
		t.Errorf("CanonicalHost: got %q, want archive.ubuntu.com (built-in remap)", r.CanonicalHost)
	}
	if r.UpstreamURL != "http://archive.ubuntu.com/ubuntu/dists/noble/InRelease" {
		t.Errorf("UpstreamURL: %q (should follow canonical, not the original geo mirror)", r.UpstreamURL)
	}
}

func TestParse_ProxyMode_PortStripped(t *testing.T) {
	p := newTestParser(t)
	r, err := p.Parse("http://archive.ubuntu.com:80/ubuntu/dists/noble/InRelease", "archive.ubuntu.com:80")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if r.CanonicalHost != "archive.ubuntu.com" {
		t.Errorf("CanonicalHost: got %q (port should be stripped)", r.CanonicalHost)
	}
	if strings.Contains(r.UpstreamURL, ":80") {
		t.Errorf("UpstreamURL should not contain :80, got %q", r.UpstreamURL)
	}
}

func TestParse_ProxyMode_RootPath(t *testing.T) {
	p := newTestParser(t)
	r, err := p.Parse("http://archive.ubuntu.com", "archive.ubuntu.com")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if r.Path != "/" {
		t.Errorf("Path: got %q, want /", r.Path)
	}
}

func TestParse_ProxyMode_RejectsUnsupportedScheme(t *testing.T) {
	p := newTestParser(t)
	_, err := p.Parse("ftp://archive.ubuntu.com/foo", "")
	if !errors.Is(err, ErrUnsupportedScheme) {
		t.Fatalf("want ErrUnsupportedScheme, got %v", err)
	}
}

// TestParse_ProxyMode_RejectsUserinfo is a security check: apt does not
// authenticate to its proxy via URL userinfo, and accepting such a URL
// would route credentials through structured logs and through Remap
// regex matchers. Reject upfront.
func TestParse_ProxyMode_RejectsUserinfo(t *testing.T) {
	p := newTestParser(t)
	cases := []struct {
		raw   string
		leaks []string // byte strings that must not appear in the error
	}{
		{"http://abc123@archive.ubuntu.com/foo", []string{"abc123"}},
		{"http://abc123:hunter2@archive.ubuntu.com/foo", []string{"abc123", "hunter2"}},
		{"https://svc%40acme:s3cret@deb.debian.org/dists/stable/InRelease",
			[]string{"svc%40acme", "s3cret"}},
	}
	for _, tc := range cases {
		_, err := p.Parse(tc.raw, "")
		if !errors.Is(err, ErrInvalidURI) {
			t.Errorf("Parse(%q): err=%v, want ErrInvalidURI", tc.raw, err)
			continue
		}
		for _, leak := range tc.leaks {
			if strings.Contains(err.Error(), leak) {
				t.Errorf("Parse(%q): error message leaks credential bytes %q: %q",
					tc.raw, leak, err.Error())
			}
		}
	}
}

func TestParse_HTTPSMagic(t *testing.T) {
	p := newTestParser(t)
	r, err := p.Parse("http://HTTPS///apt.corretto.aws/dists/stable/Release", "HTTPS")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if r.CanonicalScheme != "https" {
		t.Errorf("CanonicalScheme: got %q, want https", r.CanonicalScheme)
	}
	if r.CanonicalHost != "apt.corretto.aws" {
		t.Errorf("CanonicalHost: got %q", r.CanonicalHost)
	}
	if r.Path != "/dists/stable/Release" {
		t.Errorf("Path: got %q", r.Path)
	}
	if r.UpstreamURL != "https://apt.corretto.aws/dists/stable/Release" {
		t.Errorf("UpstreamURL: %q", r.UpstreamURL)
	}
}

func TestParse_HTTPSMagic_CaseInsensitive(t *testing.T) {
	p := newTestParser(t)
	// apt-cacher-ng accepts lowercase "https" too.
	r, err := p.Parse("http://https///apt.corretto.aws/dists/stable/Release", "https")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if r.CanonicalScheme != "https" || r.CanonicalHost != "apt.corretto.aws" {
		t.Errorf("got (%s, %s)", r.CanonicalScheme, r.CanonicalHost)
	}
}

func TestParse_HTTPSMagic_Empty(t *testing.T) {
	p := newTestParser(t)
	_, err := p.Parse("http://HTTPS///", "HTTPS")
	if !errors.Is(err, ErrInvalidHTTPSMagic) {
		t.Fatalf("want ErrInvalidHTTPSMagic, got %v", err)
	}
}

func TestParse_HTTPSMagic_OnlyHost(t *testing.T) {
	p := newTestParser(t)
	r, err := p.Parse("http://HTTPS///apt.corretto.aws", "HTTPS")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if r.CanonicalHost != "apt.corretto.aws" || r.Path != "/" {
		t.Errorf("got (%s, %s)", r.CanonicalHost, r.Path)
	}
}

func TestParse_HTTPSMagic_RejectsUserinfo(t *testing.T) {
	p := newTestParser(t)
	cases := []struct {
		name    string
		raw     string
		wantErr error
		leaks   []string
	}{
		{
			name:    "username only",
			raw:     "http://HTTPS///abc123@archive.ubuntu.com/ubuntu/foo",
			wantErr: ErrInvalidHTTPSMagic,
			leaks:   []string{"abc123", "archive.ubuntu.com"},
		},
		{
			name:    "username and password",
			raw:     "http://HTTPS///abc123:hunter2@archive.ubuntu.com/ubuntu/foo",
			wantErr: ErrInvalidHTTPSMagic,
			leaks:   []string{"abc123", "hunter2", "archive.ubuntu.com"},
		},
		{
			name:    "lowercase https magic host",
			raw:     "http://https///abc123:hunter2@apt.corretto.aws/dists/stable/Release",
			wantErr: ErrInvalidHTTPSMagic,
			leaks:   []string{"abc123", "hunter2", "apt.corretto.aws"},
		},
		{
			name:    "host only without trailing slash",
			raw:     "http://HTTPS///abc123:hunter2@apt.corretto.aws",
			wantErr: ErrInvalidHTTPSMagic,
			leaks:   []string{"abc123", "hunter2", "apt.corretto.aws"},
		},
		{
			name:    "remap collision userinfo",
			raw:     "http://HTTPS///archive.ubuntu.com:hunter2@evil.example/ubuntu/dists/noble/InRelease",
			wantErr: ErrInvalidHTTPSMagic,
			leaks:   []string{"hunter2", "evil.example"},
		},
		{
			name:    "multiple at-signs in password",
			raw:     "http://HTTPS///abc123:p@ss@apt.corretto.aws/dists/stable/Release",
			wantErr: ErrInvalidHTTPSMagic,
			leaks:   []string{"abc123", "p@ss", "apt.corretto.aws"},
		},
		{
			name:    "percent-encoded at-sign",
			raw:     "http://HTTPS///abc123:hunter2%40apt.corretto.aws/dists/stable/Release",
			wantErr: ErrInvalidHTTPSMagic,
			leaks:   []string{"abc123", "hunter2", "apt.corretto.aws"},
		},
		{
			name:    "percent-encoded slash in userinfo",
			raw:     "http://HTTPS///abc123%2Fpass:hunter2@apt.corretto.aws/dists/stable/Release",
			wantErr: ErrInvalidHTTPSMagic,
			leaks:   []string{"abc123", "hunter2", "apt.corretto.aws"},
		},
		{
			name:    "percent-encoded slash and at-sign in userinfo",
			raw:     "http://HTTPS///abc123%2Fpass:hunter2%40apt.corretto.aws/dists/stable/Release",
			wantErr: ErrInvalidHTTPSMagic,
			leaks:   []string{"abc123", "hunter2", "apt.corretto.aws"},
		},
		{
			name:    "fragment with HTTPS/// userinfo does not leak credentials",
			raw:     "http://HTTPS///abc123:hunter2@apt.corretto.aws/dists/stable/Release#frag",
			wantErr: ErrInvalidURI,
			leaks:   []string{"abc123", "hunter2", "apt.corretto.aws"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := p.Parse(tc.raw, "HTTPS")
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Parse(%q): err=%v, want %v", tc.raw, err, tc.wantErr)
			}
			for _, leak := range tc.leaks {
				if strings.Contains(err.Error(), leak) {
					t.Errorf("Parse(%q): error message leaks %q: %q", tc.raw, leak, err.Error())
				}
			}
		})
	}
}

func TestParse_HTTPSMagic_RejectsMalformedAuthority(t *testing.T) {
	p := newTestParser(t)
	cases := []struct {
		name string
		raw  string
		leak string
	}{
		{"empty host before slash", "http://HTTPS////dists/stable/Release", ""},
		{"empty hostname with port", "http://HTTPS///:443/dists/stable/Release", ":443"},
		{"empty port after colon", "http://HTTPS///apt.corretto.aws:/dists/stable/Release", "apt.corretto.aws"},
		{"non-numeric port", "http://HTTPS///apt.corretto.aws:notaport/dists/stable/Release", "notaport"},
		{"port zero", "http://HTTPS///apt.corretto.aws:0/dists/stable/Release", "apt.corretto.aws"},
		{"port out of range", "http://HTTPS///apt.corretto.aws:65536/dists/stable/Release", "65536"},
		{"unclosed IPv6 bracket", "http://HTTPS///[::1/dists/stable/Release", "[::1"},
		{"empty IPv6 bracket", "http://HTTPS///[]/dists/stable/Release", "[]"},
		{"prefix before IPv6 bracket", "http://HTTPS///foo[::1]/dists/stable/Release", "foo[::1]"},
		{"encoded query in authority", "http://HTTPS///apt.corretto.aws%3Ffoo=1/dists/stable/Release", "apt.corretto.aws"},
		{"encoded fragment in authority", "http://HTTPS///apt.corretto.aws%23frag/dists/stable/Release", "apt.corretto.aws"},
		{"encoded space in authority", "http://HTTPS///apt.corretto.aws%20evil/dists/stable/Release", "apt.corretto.aws"},
		{"zoned IPv6 in authority", "http://HTTPS///[::1%25eth0]/dists/stable/Release", "eth0"},
		{"double-encoded at-sign", "http://HTTPS///user%2540apt.corretto.aws/dists/stable/Release", "apt.corretto.aws"},
		{"encoded slash in magic prefix", "http://HTTPS/%2F/apt.corretto.aws/dists/stable/Release", "apt.corretto.aws"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := p.Parse(tc.raw, "HTTPS")
			if !errors.Is(err, ErrInvalidHTTPSMagic) {
				t.Fatalf("Parse(%q): err=%v, want ErrInvalidHTTPSMagic", tc.raw, err)
			}
			if tc.leak != "" && strings.Contains(err.Error(), tc.leak) {
				t.Errorf("Parse(%q): error message leaks raw host fragment %q: %q", tc.raw, tc.leak, err.Error())
			}
		})
	}
}

func TestParse_HTTPSMagic_ValidAuthoritiesAndPathAtSign(t *testing.T) {
	p := newTestParser(t)
	cases := []struct {
		name     string
		raw      string
		host     string
		path     string
		upstream string
	}{
		{
			name:     "explicit port",
			raw:      "http://HTTPS///apt.corretto.aws:8443/dists/stable/Release",
			host:     "apt.corretto.aws",
			path:     "/dists/stable/Release",
			upstream: "https://apt.corretto.aws:8443/dists/stable/Release",
		},
		{
			name:     "IPv4 with port",
			raw:      "http://HTTPS///127.0.0.1:4443/pool/main/h/hello/hello_2.10-2_amd64.deb",
			host:     "127.0.0.1",
			path:     "/pool/main/h/hello/hello_2.10-2_amd64.deb",
			upstream: "https://127.0.0.1:4443/pool/main/h/hello/hello_2.10-2_amd64.deb",
		},
		{
			name:     "IPv6 with port",
			raw:      "http://HTTPS///[::1]:8443/dists/stable/Release",
			host:     "[::1]",
			path:     "/dists/stable/Release",
			upstream: "https://[::1]:8443/dists/stable/Release",
		},
		{
			name:     "IPv6 without port",
			raw:      "http://HTTPS///[::1]/dists/stable/Release",
			host:     "[::1]",
			path:     "/dists/stable/Release",
			upstream: "https://[::1]/dists/stable/Release",
		},
		{
			name:     "legitimate at-sign in path",
			raw:      "http://HTTPS///apt.corretto.aws/ubuntu/dists/noble/main/dep11/icons-64x64@2.tar.gz",
			host:     "apt.corretto.aws",
			path:     "/ubuntu/dists/noble/main/dep11/icons-64x64@2.tar.gz",
			upstream: "https://apt.corretto.aws/ubuntu/dists/noble/main/dep11/icons-64x64@2.tar.gz",
		},
		{
			name:     "percent-encoded path with valid host",
			raw:      "http://HTTPS///apt.corretto.aws/ubuntu/pool/libstdc%2b%2b6.deb",
			host:     "apt.corretto.aws",
			path:     "/ubuntu/pool/libstdc++6.deb",
			upstream: "https://apt.corretto.aws/ubuntu/pool/libstdc%2b%2b6.deb",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, err := p.Parse(tc.raw, "HTTPS")
			if err != nil {
				t.Fatalf("Parse(%q): %v", tc.raw, err)
			}
			if r.CanonicalScheme != "https" || r.CanonicalHost != tc.host || r.Path != tc.path || r.UpstreamURL != tc.upstream {
				t.Errorf("Parse(%q) = (%q, %q, %q, %q), want (https, %q, %q, %q)",
					tc.raw, r.CanonicalScheme, r.CanonicalHost, r.Path, r.UpstreamURL, tc.host, tc.path, tc.upstream)
			}
		})
	}
}

func TestParse_NotMagic_HTTPSHostOnly(t *testing.T) {
	// host=HTTPS but path doesn't start with `///` — not the magic form.
	// The literal host "HTTPS" is treated as-is and case-folded. Cache
	// lookup will then fail the upstream allowlist, which is the correct
	// behavior.
	p := newTestParser(t)
	r, err := p.Parse("http://HTTPS/foo/bar", "HTTPS")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if r.CanonicalScheme != "http" {
		t.Errorf("CanonicalScheme: got %q, want http (not magic)", r.CanonicalScheme)
	}
	if r.CanonicalHost != "https" {
		t.Errorf("CanonicalHost: got %q (host should be case-folded)", r.CanonicalHost)
	}
}

func TestParse_MirrorMode_Basic(t *testing.T) {
	p, err := New(nil, []config.MirrorRule{
		{Prefix: "/ubuntu", Upstream: "http://archive.ubuntu.com/ubuntu/"},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	r, err := p.Parse("/ubuntu/dists/noble/InRelease", "cache.example.com:3142")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if r.Mode != ModeMirror {
		t.Errorf("Mode: got %s", r.Mode)
	}
	if r.CanonicalHost != "archive.ubuntu.com" {
		t.Errorf("CanonicalHost: got %q", r.CanonicalHost)
	}
	if r.Path != "/ubuntu/dists/noble/InRelease" {
		t.Errorf("Path: %q", r.Path)
	}
	if r.UpstreamURL != "http://archive.ubuntu.com/ubuntu/dists/noble/InRelease" {
		t.Errorf("UpstreamURL: %q", r.UpstreamURL)
	}
}

func TestParse_MirrorMode_PrefixMismatch(t *testing.T) {
	p, err := New(nil, []config.MirrorRule{
		{Prefix: "/ubuntu", Upstream: "http://archive.ubuntu.com/ubuntu/"},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// /ubuntu-extra must not match /ubuntu (path boundary semantics).
	if _, err := p.Parse("/ubuntu-extra/foo", ""); !errors.Is(err, ErrNoMirrorMatch) {
		t.Fatalf("want ErrNoMirrorMatch for /ubuntu-extra (boundary), got %v", err)
	}
}

func TestParse_MirrorMode_NoRoutes(t *testing.T) {
	p := newTestParser(t)
	if _, err := p.Parse("/anything", ""); !errors.Is(err, ErrNoMirrorMatch) {
		t.Fatalf("want ErrNoMirrorMatch with no mirrors configured, got %v", err)
	}
}

func TestParse_MirrorMode_TrailingSlashPrefixNormalized(t *testing.T) {
	// User wrote `/ubuntu/` (trailing slash) — must behave identically.
	p, err := New(nil, []config.MirrorRule{
		{Prefix: "/ubuntu/", Upstream: "http://archive.ubuntu.com/ubuntu/"},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	r, err := p.Parse("/ubuntu/dists/noble/InRelease", "")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if r.Path != "/ubuntu/dists/noble/InRelease" {
		t.Errorf("Path: %q", r.Path)
	}
}

func TestParse_MirrorMode_PrefixIsExactPath(t *testing.T) {
	p, err := New(nil, []config.MirrorRule{
		{Prefix: "/ubuntu", Upstream: "http://archive.ubuntu.com/ubuntu"},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	r, err := p.Parse("/ubuntu", "")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	// Upstream basePath="/ubuntu", request rest="/" → "/ubuntu"
	if r.Path != "/ubuntu" {
		t.Errorf("Path: %q", r.Path)
	}
}

func TestParse_MirrorMode_HTTPSUpstream(t *testing.T) {
	p, err := New(nil, []config.MirrorRule{
		{Prefix: "/corretto", Upstream: "https://apt.corretto.aws/"},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	r, err := p.Parse("/corretto/dists/stable/Release", "")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if r.CanonicalScheme != "https" {
		t.Errorf("CanonicalScheme: got %q", r.CanonicalScheme)
	}
	if r.UpstreamURL != "https://apt.corretto.aws/dists/stable/Release" {
		t.Errorf("UpstreamURL: %q", r.UpstreamURL)
	}
}

func TestParse_MirrorMode_RootPrefix(t *testing.T) {
	p, err := New(nil, []config.MirrorRule{
		{Prefix: "/", Upstream: "http://archive.ubuntu.com/ubuntu/"},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	r, err := p.Parse("/dists/noble/InRelease", "")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if r.UpstreamURL != "http://archive.ubuntu.com/ubuntu/dists/noble/InRelease" {
		t.Errorf("UpstreamURL: %q", r.UpstreamURL)
	}
}

func TestNew_RejectsBadRemapRegex(t *testing.T) {
	_, err := New([]config.RemapRule{
		{MatchHostRegex: "(", CanonicalHost: "x"},
	}, nil)
	if err == nil {
		t.Fatal("want compile error from bad regex")
	}
}

func TestNew_RejectsEmptyRemapField(t *testing.T) {
	_, err := New([]config.RemapRule{
		{MatchHostRegex: "", CanonicalHost: "x"},
	}, nil)
	if err == nil {
		t.Fatal("want error for empty match_host_regex")
	}
	_, err = New([]config.RemapRule{
		{MatchHostRegex: "^x$", CanonicalHost: ""},
	}, nil)
	if err == nil {
		t.Fatal("want error for empty canonical_host")
	}
}

func TestNew_RejectsBadMirror(t *testing.T) {
	cases := []config.MirrorRule{
		{Prefix: "ubuntu", Upstream: "http://x/"}, // missing leading /
		{Prefix: "/ubuntu", Upstream: ""},         // empty upstream
		{Prefix: "/ubuntu", Upstream: "ftp://x/"}, // bad scheme
		{Prefix: "/ubuntu", Upstream: "http:///"}, // missing host
	}
	for i, c := range cases {
		if _, err := New(nil, []config.MirrorRule{c}); err == nil {
			t.Errorf("case %d: want error for %+v", i, c)
		}
	}
}

func TestRemap_UserRulesBeforeBuiltins(t *testing.T) {
	// User rule that targets archive.ubuntu.com itself — should win over
	// the built-in identity. This is the SPEC §3.2 "override built-ins"
	// scenario.
	p, err := New([]config.RemapRule{
		{MatchHostRegex: `^archive\.ubuntu\.com$`, CanonicalHost: "internal.example.com"},
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	r, err := p.Parse("http://archive.ubuntu.com/ubuntu/foo", "archive.ubuntu.com")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if r.CanonicalHost != "internal.example.com" {
		t.Errorf("CanonicalHost: got %q, want internal.example.com (user rule must win)", r.CanonicalHost)
	}
}

func TestRemap_BuiltinFiresWhenNoUserRuleMatches(t *testing.T) {
	p, err := New([]config.RemapRule{
		{MatchHostRegex: `^never-matches\.example\.com$`, CanonicalHost: "wrong.example.com"},
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	r, err := p.Parse("http://us.archive.ubuntu.com/foo", "us.archive.ubuntu.com")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if r.CanonicalHost != "archive.ubuntu.com" {
		t.Errorf("CanonicalHost: got %q (built-in should fire)", r.CanonicalHost)
	}
}

func TestRemap_BuiltinDebianGeo(t *testing.T) {
	p := newTestParser(t)
	for _, host := range []string{"de.debian.org", "ftp.de.debian.org", "deb.debian.org"} {
		r, err := p.Parse("http://"+host+"/debian/dists/stable/InRelease", host)
		if err != nil {
			t.Fatalf("Parse %s: %v", host, err)
		}
		if r.CanonicalHost != "deb.debian.org" {
			t.Errorf("%s -> got %q, want deb.debian.org", host, r.CanonicalHost)
		}
	}
}

func TestRemap_NoRuleKeepsHost(t *testing.T) {
	p := newTestParser(t)
	r, err := p.Parse("http://apt.corretto.aws/foo", "apt.corretto.aws")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if r.CanonicalHost != "apt.corretto.aws" {
		t.Errorf("CanonicalHost: got %q, want apt.corretto.aws (passthrough)", r.CanonicalHost)
	}
}

func TestRemap_AnchoredPatterns(t *testing.T) {
	// The built-ins are anchored: a hostname that contains a built-in
	// pattern as a substring must not match. This guards against an
	// attacker-controlled host like "archive.ubuntu.com.attacker.tld".
	p := newTestParser(t)
	r, err := p.Parse("http://archive.ubuntu.com.attacker.tld/foo", "archive.ubuntu.com.attacker.tld")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if r.CanonicalHost != "archive.ubuntu.com.attacker.tld" {
		t.Errorf("CanonicalHost: got %q, want passthrough (anchored regex must not match suffix)", r.CanonicalHost)
	}
}

func TestIsMetadata(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{"/ubuntu/dists/noble/InRelease", true},
		{"/ubuntu/dists/noble/Release", true},
		{"/ubuntu/dists/noble/Release.gpg", true},
		{"/ubuntu/dists/noble/main/binary-amd64/Packages", true},
		{"/ubuntu/dists/noble/main/binary-amd64/Packages.gz", true},
		{"/ubuntu/dists/noble/main/binary-amd64/Packages.xz", true},
		{"/ubuntu/dists/noble/main/source/Sources.gz", true},
		{"/ubuntu/dists/noble/main/Contents-amd64.gz", true},
		{"/ubuntu/dists/noble/main/i18n/Translation-en.bz2", true},
		{"/ubuntu/dists/noble/main/dep11/Components-amd64.yml.gz", true},
		{"/ubuntu/dists/noble/main/dep11/icons-32x32.tar.gz", true},
		{"/ubuntu/dists/noble/main/binary-amd64/Packages.diff/Index", true},
		{"/ubuntu/dists/noble/main/binary-amd64/by-hash/SHA256/abc", true},
		{"/ubuntu/pool/main/h/hello/hello_2.10-2_amd64.deb", false},
		{"/ubuntu/pool/main/h/hello/hello_2.10-2_amd64.udeb", false},
		{"/ubuntu/dists/noble/main/binary-amd64/Index", false}, // not under a *.diff/
		{"", false},
		{"/", false},
	}
	for _, c := range cases {
		got := IsMetadata(c.path)
		if got != c.want {
			t.Errorf("IsMetadata(%q) = %v, want %v", c.path, got, c.want)
		}
	}
}

// TestParse_Revalidate: a request is marked Revalidate when its file is
// neither apt metadata (the suite's freshness check keeps that current)
// nor a file whose name fixes its bytes. The cache asks upstream before it
// serves a cached copy of such a file.
func TestParse_Revalidate(t *testing.T) {
	cases := []struct {
		path string
		want bool
		why  string
	}{
		// The report (issue #19's follow-up): "current" moves at each
		// upgrader update, and meta-release is edited in place.
		{"/ubuntu/dists/resolute-updates/main/dist-upgrader-all/current/ReleaseAnnouncement", true, "upgrader announcement"},
		{"/ubuntu/dists/resolute-updates/main/dist-upgrader-all/current/resolute.tar.gz", true, "upgrader tarball: no version in its name"},
		{"/ubuntu/dists/resolute-updates/main/dist-upgrader-all/current/resolute.tar.gz.gpg", true, "upgrader signature"},
		{"/meta-release-lts", true, "release list"},
		{"/meta-release", true, "release list"},
		// Other files published at a URL that changes its content.
		{"/debian/dists/trixie/main/installer-amd64/current/images/netboot/netboot.tar.gz", true, "installer image under current/"},
		{"/debian/dists/trixie/main/installer-amd64/current/images/SHA256SUMS", true, "installer checksums"},
		{"/linux/ubuntu/gpg", true, "repository key"},
		{"/keys/microsoft.asc", true, "repository key"},
		{"/ubuntu/dists/noble/main/cnf/Commands-amd64.xz", true, "command-not-found index, no metadata prefix"},
		{"/ubuntu/", true, "directory listing"},
		{"/", true, "root"},

		// A name that carries its version: never asked about again.
		{"/ubuntu/pool/main/h/hello/hello_2.10-2_amd64.deb", false, "deb"},
		{"/ubuntu/pool/main/h/hello/hello_2.10-2_amd64.udeb", false, "udeb"},
		{"/ubuntu/pool/main/h/hello/hello-dbgsym_2.10-2_amd64.ddeb", false, "ddeb"},
		{"/ubuntu/pool/main/h/hello/hello_2.10-2.dsc", false, "dsc"},
		{"/ubuntu/pool/main/h/hello/hello_2.10.orig.tar.gz", false, "source tarball"},
		{"/ubuntu/pool/main/h/hello/hello_2.10.orig.tar.gz.asc", false, "source tarball signature"},
		{"/ubuntu/pool/main/h/hello/hello_2.10-2.debian.tar.xz", false, "debian tarball"},
		{"/ubuntu/pool/main/h/hello/hello_2.10-2.diff.gz", false, "source diff"},
		{"/flat/hello_2.10-2_amd64.deb", false, "deb of a flat repository"},
		// A pdiff patch is named by its timestamp.
		{"/debian/dists/sid/main/binary-amd64/Packages.diff/2026-11-28-0804.24.gz", false, "pdiff patch"},
		{"/debian/dists/sid/main/binary-amd64/Packages.diff/T-2026-11-28-0804.24-F-2026-11-27-2004.13.gz", false, "merged pdiff patch"},
		{"/debian/dists/sid/main/i18n/Translation-en.diff/2026-11-28-0804.24.gz", false, "pdiff patch of a translation"},

		// Apt metadata: the suite's check and adoption, not this.
		{"/ubuntu/dists/noble/InRelease", false, "anchor"},
		{"/ubuntu/dists/noble/Release.gpg", false, "anchor"},
		{"/ubuntu/dists/noble/main/binary-amd64/Packages.xz", false, "index"},
		{"/ubuntu/dists/noble/main/binary-amd64/by-hash/SHA256/abc", false, "by-hash"},
		{"/debian/dists/sid/main/binary-amd64/Packages.diff/Index", false, "pdiff index"},
		{"/ubuntu/dists/noble/main/dep11/icons-64x64.tar.gz", false, "appstream icons"},
	}
	p, err := New(nil, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, c := range cases {
		r, err := p.Parse("http://archive.example.org"+c.path, "")
		if err != nil {
			t.Errorf("Parse(%q): %v", c.path, err)
			continue
		}
		if r.Revalidate != c.want {
			t.Errorf("Parse(%q).Revalidate = %v, want %v (%s)", c.path, r.Revalidate, c.want, c.why)
		}
		if r.Revalidate && r.IsMetadata {
			t.Errorf("Parse(%q): Revalidate and IsMetadata are both set", c.path)
		}
	}
}

func TestSuitePath(t *testing.T) {
	cases := []struct {
		path string
		want string
	}{
		{"/ubuntu/dists/noble/InRelease", "/ubuntu/dists/noble"},
		{"/ubuntu/dists/noble", ""}, // spec C2: a suite needs a member
		{"/ubuntu/dists/noble/main/binary-amd64/Packages.gz", "/ubuntu/dists/noble"},
		{"/dists/stable/Release", "/dists/stable"},  // no repo prefix
		{"/dists/stable", ""},                       // spec C2: a suite needs a member
		{"/ubuntu/pool/main/h/hello/hello.deb", ""}, // not under /dists/
		{"/", ""}, // root
		{"", ""},  // empty
		{"/debian/dists/bookworm-updates/InRelease", "/debian/dists/bookworm-updates"},
		// nested repo paths
		{"/some/deep/repo/dists/sid/InRelease", "/some/deep/repo/dists/sid"},
		// flat repositories (spec C2; aptpath.TestSuitePath_Flat owns the table)
		{"/core:/stable:/v1.34/deb/InRelease", "/core:/stable:/v1.34/deb"},
		{"/core:/stable:/v1.34/deb/./Packages.gz", "/core:/stable:/v1.34/deb/."},
		{"/core:/stable:/v1.34/deb/amd64/kubelet_1.34.1-1.1_amd64.deb", ""},
		{"/InRelease", ""},
	}
	for _, c := range cases {
		got := SuitePath(c.path)
		if got != c.want {
			t.Errorf("SuitePath(%q) = %q, want %q", c.path, got, c.want)
		}
	}
}

// Spec C2 and §7: Parse decodes the request URI before the grammar runs,
// so "%2E" and "." land on the same suite (the `deb <uri> ./` twin), and
// the pkgs.k8s.io shape maps to its literal directory (PR #8's evidence).
// A flat .deb and a host-root anchor get no suite.
func TestParse_FlatSuites(t *testing.T) {
	p := newTestParser(t)
	for _, c := range []struct {
		uri, path, suite string
	}{
		{"https://pkgs.k8s.io/core:/stable:/v1.34/deb/InRelease", "/core:/stable:/v1.34/deb/InRelease", "/core:/stable:/v1.34/deb"},
		{"http://h.example/repo/InRelease", "/repo/InRelease", "/repo"},
		{"http://h.example/repo/./InRelease", "/repo/./InRelease", "/repo/."},
		{"http://h.example/repo/%2E/InRelease", "/repo/./InRelease", "/repo/."},
		{"http://h.example/repo/%2e/Packages.gz", "/repo/./Packages.gz", "/repo/."},
		{"http://h.example/repo/amd64/x_1_amd64.deb", "/repo/amd64/x_1_amd64.deb", ""},
		{"http://h.example/InRelease", "/InRelease", ""},
		{"http://h.example/repo/%252E/InRelease", "/repo/%2E/InRelease", ""}, // a decoded '%': no suite
	} {
		r, err := p.Parse(c.uri, "")
		if err != nil {
			t.Fatalf("Parse(%q): %v", c.uri, err)
		}
		if r.Path != c.path || r.SuitePath != c.suite {
			t.Errorf("Parse(%q) = path %q, suite %q; want %q, %q", c.uri, r.Path, r.SuitePath, c.path, c.suite)
		}
	}
}

func TestStripPort(t *testing.T) {
	cases := []struct{ in, want string }{
		{"archive.ubuntu.com", "archive.ubuntu.com"},
		{"archive.ubuntu.com:80", "archive.ubuntu.com"},
		{"archive.ubuntu.com:3142", "archive.ubuntu.com"},
		{"[::1]", "[::1]"},
		{"[::1]:80", "[::1]"},
		{"[2001:db8::1]:443", "[2001:db8::1]"},
		{"", ""},
	}
	for _, c := range cases {
		got := stripPort(c.in)
		if got != c.want {
			t.Errorf("stripPort(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestParse_ProxyMode_RejectsRelativeForm(t *testing.T) {
	p := newTestParser(t)
	// A path-only request line like "foo/bar" (no leading /) is neither
	// proxy nor mirror form. Must be rejected.
	if _, err := p.Parse("foo/bar", ""); !errors.Is(err, ErrInvalidURI) {
		t.Fatalf("want ErrInvalidURI, got %v", err)
	}
}

func TestParse_ProxyMode_AcceptsHEAD_StyleURL(t *testing.T) {
	// HEAD requests carry the same absolute-URI form. There's no method
	// distinction inside this package — verify Parse is method-agnostic.
	p := newTestParser(t)
	r, err := p.Parse("http://archive.ubuntu.com/ubuntu/dists/noble/InRelease", "")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if r.Mode != ModeProxy {
		t.Errorf("Mode: got %s", r.Mode)
	}
}

func TestModeString(t *testing.T) {
	if ModeProxy.String() != "proxy" {
		t.Errorf("ModeProxy.String() = %q", ModeProxy.String())
	}
	if ModeMirror.String() != "mirror" {
		t.Errorf("ModeMirror.String() = %q", ModeMirror.String())
	}
	if got := Mode(99).String(); got != "Mode(99)" {
		t.Errorf("Mode(99).String() = %q", got)
	}
}

func TestParse_PreservesUpstreamPort_NoRemapMatch(t *testing.T) {
	// Codex HIGH finding: a non-default port like :8080 must reach the
	// upstream URL even though it's stripped from the canonical cache key.
	// 127.0.0.1 doesn't match any built-in remap rule.
	p := newTestParser(t)
	r, err := p.Parse("http://127.0.0.1:8080/repo/dists/noble/InRelease", "")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if r.CanonicalHost != "127.0.0.1" {
		t.Errorf("CanonicalHost: got %q, want 127.0.0.1 (port stripped from cache key)", r.CanonicalHost)
	}
	if r.UpstreamURL != "http://127.0.0.1:8080/repo/dists/noble/InRelease" {
		t.Errorf("UpstreamURL: got %q, want :8080 preserved", r.UpstreamURL)
	}
}

func TestParse_PreservesUpstreamPort_MirrorMode(t *testing.T) {
	// Same fix in mirror mode: an upstream URL with explicit port must
	// keep the port through to UpstreamURL.
	p, err := New(nil, []config.MirrorRule{
		{Prefix: "/local", Upstream: "http://127.0.0.1:9999/repo/"},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	r, err := p.Parse("/local/dists/noble/InRelease", "")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if r.CanonicalHost != "127.0.0.1" {
		t.Errorf("CanonicalHost: got %q", r.CanonicalHost)
	}
	if r.UpstreamURL != "http://127.0.0.1:9999/repo/dists/noble/InRelease" {
		t.Errorf("UpstreamURL: got %q, want :9999 preserved", r.UpstreamURL)
	}
}

func TestParse_DropsPortWhenRemapFires(t *testing.T) {
	// When a remap rule matches, the user has signaled "treat this as
	// the canonical archive name", which is a public hostname on the
	// scheme's default port. Port from the original request is dropped.
	p := newTestParser(t)
	r, err := p.Parse("http://us.archive.ubuntu.com:8080/ubuntu/foo", "")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if r.CanonicalHost != "archive.ubuntu.com" {
		t.Errorf("CanonicalHost: got %q", r.CanonicalHost)
	}
	if strings.Contains(r.UpstreamURL, ":8080") {
		t.Errorf("UpstreamURL %q must drop port through remap", r.UpstreamURL)
	}
}

// TestParse_DropsQueryString pins issue #19: a query string on the request
// line is dropped, so the request gets the cache key and the upstream URL
// of its path alone. Ubuntu's release upgrader sends
// ".../ReleaseAnnouncement?lang=C" through the apt proxy and gives up on
// any HTTP error; the parser used to answer it with ErrInvalidURI (a 400).
func TestParse_DropsQueryString(t *testing.T) {
	p, err := New(nil, []config.MirrorRule{
		{Prefix: "/ubuntu", Upstream: "http://archive.ubuntu.com/ubuntu/"},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	cases := []struct {
		name     string
		uri      string
		mode     Mode
		scheme   string
		host     string
		path     string
		upstream string
	}{
		{
			name:     "proxy mode: the release upgrader's announcement",
			uri:      "http://archive.ubuntu.com/ubuntu/dists/resolute-updates/main/dist-upgrader-all/current/ReleaseAnnouncement?lang=C",
			mode:     ModeProxy,
			scheme:   "http",
			host:     "archive.ubuntu.com",
			path:     "/ubuntu/dists/resolute-updates/main/dist-upgrader-all/current/ReleaseAnnouncement",
			upstream: "http://archive.ubuntu.com/ubuntu/dists/resolute-updates/main/dist-upgrader-all/current/ReleaseAnnouncement",
		},
		{
			name:     "mirror mode",
			uri:      "/ubuntu/dists/noble/InRelease?x=1",
			mode:     ModeMirror,
			scheme:   "http",
			host:     "archive.ubuntu.com",
			path:     "/ubuntu/dists/noble/InRelease",
			upstream: "http://archive.ubuntu.com/ubuntu/dists/noble/InRelease",
		},
		{
			name:     "HTTPS/// magic",
			uri:      "http://HTTPS///apt.corretto.aws/dists/stable/Release?x=1",
			mode:     ModeProxy,
			scheme:   "https",
			host:     "apt.corretto.aws",
			path:     "/dists/stable/Release",
			upstream: "https://apt.corretto.aws/dists/stable/Release",
		},
		{
			// The CONNECT pipeline hands the handler this form for a
			// tunneled request (connect.go builds "https://" + host +
			// the inner request line's target).
			name:     "https absolute form of a tunneled request",
			uri:      "https://apt.corretto.aws/dists/stable/Release?x=1",
			mode:     ModeProxy,
			scheme:   "https",
			host:     "apt.corretto.aws",
			path:     "/dists/stable/Release",
			upstream: "https://apt.corretto.aws/dists/stable/Release",
		},
		{
			name:     "a query holding slashes, dot segments and a second question mark",
			uri:      "http://archive.ubuntu.com/ubuntu/pool/main/h/hello/hello_2.10-3_amd64.deb?a=/../../etc/passwd&b=?",
			mode:     ModeProxy,
			scheme:   "http",
			host:     "archive.ubuntu.com",
			path:     "/ubuntu/pool/main/h/hello/hello_2.10-3_amd64.deb",
			upstream: "http://archive.ubuntu.com/ubuntu/pool/main/h/hello/hello_2.10-3_amd64.deb",
		},
		{
			name:     "a query directly after the authority",
			uri:      "http://archive.ubuntu.com?x=1",
			mode:     ModeProxy,
			scheme:   "http",
			host:     "archive.ubuntu.com",
			path:     "/",
			upstream: "http://archive.ubuntu.com/",
		},
		{
			// Only the request line's query is dropped: a percent-encoded
			// question mark is part of the file's name. (The upstream URL
			// is re-encoded with lowercase hex, as apt writes it:
			// aptpath's encode tests.)
			name:     "an encoded question mark stays in the path",
			uri:      "http://archive.ubuntu.com/ubuntu/pool/a%3Fb.deb?x=1",
			mode:     ModeProxy,
			scheme:   "http",
			host:     "archive.ubuntu.com",
			path:     "/ubuntu/pool/a?b.deb",
			upstream: "http://archive.ubuntu.com/ubuntu/pool/a%3fb.deb",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r, err := p.Parse(c.uri, "")
			if err != nil {
				t.Fatalf("Parse(%q): %v", c.uri, err)
			}
			if r.Mode != c.mode {
				t.Errorf("Mode = %v, want %v", r.Mode, c.mode)
			}
			if r.CanonicalScheme != c.scheme || r.CanonicalHost != c.host || r.Path != c.path {
				t.Errorf("cache key = (%q, %q, %q), want (%q, %q, %q)",
					r.CanonicalScheme, r.CanonicalHost, r.Path, c.scheme, c.host, c.path)
			}
			if r.UpstreamURL != c.upstream {
				t.Errorf("UpstreamURL = %q, want %q", r.UpstreamURL, c.upstream)
			}
		})
	}
}

// TestParse_QueryKeepsMetadataClassification: an index requested with a
// query is still the index, with its suite — the classification reads the
// path the query was dropped from.
func TestParse_QueryKeepsMetadataClassification(t *testing.T) {
	p := newTestParser(t)
	r, err := p.Parse("http://archive.ubuntu.com/ubuntu/dists/noble/InRelease?x=1", "")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !r.IsMetadata {
		t.Errorf("IsMetadata = false, want true")
	}
	if r.SuitePath != "/ubuntu/dists/noble" {
		t.Errorf("SuitePath = %q, want %q", r.SuitePath, "/ubuntu/dists/noble")
	}
}

// TestParse_RejectsFragmentAfterQuery: dropping the query does not let a
// fragment through with it (a parser that cut the request line at its
// first "?" would).
func TestParse_RejectsFragmentAfterQuery(t *testing.T) {
	p, err := New(nil, []config.MirrorRule{
		{Prefix: "/ubuntu", Upstream: "http://archive.ubuntu.com/ubuntu/"},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, uri := range []string{
		"http://archive.ubuntu.com/ubuntu/Packages?x=1#frag",
		"/ubuntu/Packages?x=1#frag",
	} {
		if _, err := p.Parse(uri, ""); !errors.Is(err, ErrInvalidURI) {
			t.Errorf("Parse(%q): want ErrInvalidURI for the fragment, got %v", uri, err)
		}
	}
}

func TestParse_RejectsFragment_ProxyMode(t *testing.T) {
	p := newTestParser(t)
	_, err := p.Parse("http://archive.ubuntu.com/ubuntu/Packages#frag", "")
	if !errors.Is(err, ErrInvalidURI) {
		t.Fatalf("want ErrInvalidURI for fragment, got %v", err)
	}
}

func TestParse_HostCaseInsensitive(t *testing.T) {
	// A mixed-case hostname must match built-in remap rules and produce
	// the same canonical form as the lowercase variant.
	p := newTestParser(t)
	r, err := p.Parse("http://US.ARCHIVE.UBUNTU.COM/ubuntu/foo", "")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if r.CanonicalHost != "archive.ubuntu.com" {
		t.Errorf("CanonicalHost: got %q (should match remap regardless of case)", r.CanonicalHost)
	}
}

func TestParse_TrailingDotStripped(t *testing.T) {
	// FQDN form ("archive.ubuntu.com.") must canonicalize identically.
	p := newTestParser(t)
	r, err := p.Parse("http://archive.ubuntu.com./ubuntu/foo", "")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if r.CanonicalHost != "archive.ubuntu.com" {
		t.Errorf("CanonicalHost: got %q (trailing FQDN dot must be stripped)", r.CanonicalHost)
	}
}

func TestNew_RejectsMirrorWithUserinfo(t *testing.T) {
	_, err := New(nil, []config.MirrorRule{
		{Prefix: "/u", Upstream: "http://user:pass@archive.ubuntu.com/ubuntu/"},
	})
	if !errors.Is(err, ErrInvalidMirror) {
		t.Fatalf("want ErrInvalidMirror for userinfo, got %v", err)
	}
}

func TestNew_RejectsMirrorWithQuery(t *testing.T) {
	_, err := New(nil, []config.MirrorRule{
		{Prefix: "/u", Upstream: "http://archive.ubuntu.com/ubuntu/?token=abc"},
	})
	if !errors.Is(err, ErrInvalidMirror) {
		t.Fatalf("want ErrInvalidMirror for query, got %v", err)
	}
}

func TestNew_RejectsMirrorWithFragment(t *testing.T) {
	_, err := New(nil, []config.MirrorRule{
		{Prefix: "/u", Upstream: "http://archive.ubuntu.com/ubuntu/#frag"},
	})
	if !errors.Is(err, ErrInvalidMirror) {
		t.Fatalf("want ErrInvalidMirror for fragment, got %v", err)
	}
}

func TestSplitHostPort(t *testing.T) {
	cases := []struct{ in, host, port string }{
		{"archive.ubuntu.com", "archive.ubuntu.com", ""},
		{"archive.ubuntu.com:80", "archive.ubuntu.com", "80"},
		{"[::1]", "[::1]", ""},
		{"[::1]:80", "[::1]", "80"},
		{"[2001:db8::1]:443", "[2001:db8::1]", "443"},
		{"", "", ""},
	}
	for _, c := range cases {
		gotHost, gotPort := splitHostPort(c.in)
		if gotHost != c.host || gotPort != c.port {
			t.Errorf("splitHostPort(%q) = (%q, %q), want (%q, %q)", c.in, gotHost, gotPort, c.host, c.port)
		}
	}
}

func TestJoinMirrorPath(t *testing.T) {
	cases := []struct {
		basePath, rest, want string
	}{
		{"/", "/dists/noble/InRelease", "/dists/noble/InRelease"},
		{"", "/dists/noble/InRelease", "/dists/noble/InRelease"},
		{"/", "", "/"},
		{"/ubuntu", "/dists/noble", "/ubuntu/dists/noble"},
		{"/ubuntu/", "/dists/noble", "/ubuntu/dists/noble"}, // trailing slash collapsed
		{"/ubuntu", "", "/ubuntu"},                          // exact-prefix-match → mirror root
	}
	for _, c := range cases {
		got := joinMirrorPath(c.basePath, c.rest)
		if got != c.want {
			t.Errorf("joinMirrorPath(%q, %q) = %q, want %q", c.basePath, c.rest, got, c.want)
		}
	}
}

// TestCanonicalHosts_BuiltinsAlone proves that with no user rules
// configured, the closed set returned by CanonicalHosts contains
// the SPEC §3.3 built-in canonical-host literals, deduplicated and
// sorted. Used by SPEC6 §5.3 `tls_mitm_enabled` to compute
// `match_count` against the allowlist regex.
func TestCanonicalHosts_BuiltinsAlone(t *testing.T) {
	p, err := New(nil, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	hosts := p.CanonicalHosts()
	if len(hosts) == 0 {
		t.Fatal("expected non-empty built-in canonical-host set")
	}
	saw := false
	for _, h := range hosts {
		if h == "archive.ubuntu.com" {
			saw = true
			break
		}
	}
	if !saw {
		t.Errorf("expected archive.ubuntu.com in built-in set, got %v", hosts)
	}
	for i := 1; i < len(hosts); i++ {
		if hosts[i-1] >= hosts[i] {
			t.Errorf("CanonicalHosts not sorted at index %d: %q vs %q", i, hosts[i-1], hosts[i])
		}
	}
}

// TestCanonicalHosts_UserRulesIncluded proves a user-supplied rule
// contributes its canonicalHost to the returned set.
func TestCanonicalHosts_UserRulesIncluded(t *testing.T) {
	user := []config.RemapRule{
		{MatchHostRegex: `^foo\.example\.com$`, CanonicalHost: "internal.example.com"},
	}
	p, err := New(user, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	hosts := p.CanonicalHosts()
	saw := false
	for _, h := range hosts {
		if h == "internal.example.com" {
			saw = true
			break
		}
	}
	if !saw {
		t.Errorf("expected internal.example.com in returned set, got %v", hosts)
	}
}

// TestCanonicalHosts_DuplicatesCollapsed proves duplicates across
// rules collapse to a single entry — important so the §5.3
// total_canonical_hosts denominator is not inflated by aliases.
func TestCanonicalHosts_DuplicatesCollapsed(t *testing.T) {
	user := []config.RemapRule{
		{MatchHostRegex: `^a\.example\.com$`, CanonicalHost: "shared.example.com"},
		{MatchHostRegex: `^b\.example\.com$`, CanonicalHost: "shared.example.com"},
	}
	p, err := New(user, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	hosts := p.CanonicalHosts()
	count := 0
	for _, h := range hosts {
		if h == "shared.example.com" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("expected shared.example.com exactly once, got %d times in %v", count, hosts)
	}
}

func TestParse_ControlBytesRejected(t *testing.T) {
	p, err := New(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, uri := range []string{
		"http://archive.ubuntu.com/ubuntu/dists/noble/In%00Release",
		"http://archive.ubuntu.com/ubuntu/dists/noble/In%0aRelease",
		"http://archive.ubuntu.com/ubuntu/dists/noble/In%7fRelease",
	} {
		if _, err := p.Parse(uri, ""); !errors.Is(err, ErrInvalidPath) {
			t.Errorf("Parse(%q) err = %v, want ErrInvalidPath", uri, err)
		}
	}
}

// Spec C1 / S-3: a decoded '#' must not truncate the upstream URL nor
// mint a suite.
func TestParse_EncodedHashKeepsKeyAndURLInSync(t *testing.T) {
	p, err := New(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	req, err := p.Parse("http://archive.ubuntu.com/ubuntu%23x/dists/noble/InRelease", "")
	if err != nil {
		t.Fatal(err)
	}
	if req.Path != "/ubuntu#x/dists/noble/InRelease" {
		t.Fatalf("Path = %q", req.Path)
	}
	if req.SuitePath != "" {
		t.Errorf("SuitePath = %q, want none", req.SuitePath)
	}
	if want := "http://archive.ubuntu.com/ubuntu%23x/dists/noble/InRelease"; req.UpstreamURL != want {
		t.Errorf("UpstreamURL = %q, want %q", req.UpstreamURL, want)
	}
}

func TestParse_UpstreamURLUsesAptEncoding(t *testing.T) {
	p, err := New(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	req, err := p.Parse("http://archive.ubuntu.com/ubuntu/pool/main/g/gcc/libstdc%2b%2b6_14.2.0-4ubuntu2~24.04_amd64.deb", "")
	if err != nil {
		t.Fatal(err)
	}
	want := "http://archive.ubuntu.com/ubuntu/pool/main/g/gcc/libstdc%2b%2b6_14.2.0-4ubuntu2%7e24.04_amd64.deb"
	if req.UpstreamURL != want {
		t.Errorf("UpstreamURL = %q, want %q", req.UpstreamURL, want)
	}
}

// Mirror mode (abs_path request line) goes through the same checks.
func TestParse_MirrorModeControlBytesAndEncoding(t *testing.T) {
	p, err := New(nil, []config.MirrorRule{
		{Prefix: "/ubuntu", Upstream: "http://archive.ubuntu.com/ubuntu/"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Parse("/ubuntu/dists/noble/In%00Release", "cache.example.com:3142"); !errors.Is(err, ErrInvalidPath) {
		t.Errorf("mirror control byte: err = %v, want ErrInvalidPath", err)
	}
	req, err := p.Parse("/ubuntu/pool/main/g/gcc/libstdc%2b%2b6_14.2.0-4ubuntu2~24.04_amd64.deb", "cache.example.com:3142")
	if err != nil {
		t.Fatal(err)
	}
	if want := "http://archive.ubuntu.com/ubuntu/pool/main/g/gcc/libstdc%2b%2b6_14.2.0-4ubuntu2%7e24.04_amd64.deb"; req.UpstreamURL != want {
		t.Errorf("mirror UpstreamURL = %q, want %q", req.UpstreamURL, want)
	}
}

// Ruling PG-2: a Debian pool artifact's basename is never metadata,
// whatever prefix it starts with — a package named icons-foo, a flat
// repository's Packages_1.0_all.deb — in a dists/ pool or a flat directory.
func TestIsMetadata_PoolArtifactsAreNeverMetadata(t *testing.T) {
	for _, base := range []string{"icons-foo_1.0_all.deb", "Packages_1.0_all.deb", "Sources-x_1.0_amd64.udeb",
		"Contents-y_1.0_amd64.ddeb", "icons-theme_2.0.dsc", "icons-theme_2.0.orig.tar.xz", "icons-theme_2.0-1.debian.tar.xz",
		"icons-theme_2.0-1.diff.gz", "Translation-z_1.0_amd64.buildinfo", "Components-w_1.0_amd64.changes"} {
		for _, dir := range []string{"/ubuntu/pool/main/i/icons-theme/", "/repo/flat/"} {
			if IsMetadata(dir + base) {
				t.Errorf("IsMetadata(%q) = true, want false (a pool artifact)", dir+base)
			}
		}
	}
}

// Ruling PG-2's other side: every real metadata basename stays metadata,
// and by-hash and .diff/Index keep their rules.
func TestIsMetadata_RealMetadataNamesStayMetadata(t *testing.T) {
	for _, base := range []string{"Packages", "Packages.xz", "Sources.gz", "Contents-amd64.gz", "Contents-udeb-amd64.gz",
		"Contents-source.gz", "Translation-en.bz2", "Translation-pt_BR.xz", "Components-amd64.yml.gz", "icons-48x48.tar.gz",
		"icons-64x64@2.tar.gz", "InRelease", "Release", "Release.gpg"} {
		for _, dir := range []string{"/ubuntu/dists/noble/main/", "/repo/flat/"} {
			if !IsMetadata(dir + base) {
				t.Errorf("IsMetadata(%q) = false, want true", dir+base)
			}
		}
	}
	for _, p := range []string{"/ubuntu/dists/noble/main/binary-amd64/by-hash/SHA256/icons-foo_1.0_all.deb",
		"/repo/flat/Packages.diff/Index"} {
		if !IsMetadata(p) {
			t.Errorf("IsMetadata(%q) = false, want true", p)
		}
	}
}
