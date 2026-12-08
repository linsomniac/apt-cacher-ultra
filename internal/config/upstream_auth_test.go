package config

import (
	"strings"
	"testing"
)

// loadUpstreamAuth loads a config consisting of a minimal [cache] block
// plus the given extra TOML.
func loadUpstreamAuth(t *testing.T, extra string) (*Config, error) {
	t.Helper()
	dir := t.TempDir()
	path := writeTOML(t, dir, "config.toml", `
[cache]
dir = "`+dir+`"
`+extra)
	return Load(path)
}

func wantErr(t *testing.T, err error, subs ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected an error containing %q, got nil", subs)
	}
	for _, s := range subs {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("error %q does not contain %q", err, s)
		}
	}
}

func TestUpstreamAuth_AbsentIsEmpty(t *testing.T) {
	cfg, err := loadUpstreamAuth(t, "")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.UpstreamAuth) != 0 {
		t.Errorf("len = %d, want 0", len(cfg.UpstreamAuth))
	}
}

func TestUpstreamAuth_Defaults(t *testing.T) {
	cfg, err := loadUpstreamAuth(t, `
[[upstream_auth]]
host = "ESM.Ubuntu.com"
client_auth = "upstream"
`)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	r := cfg.UpstreamAuth[0]
	if r.Host != "esm.ubuntu.com" {
		t.Errorf("Host = %q", r.Host)
	}
	if r.PathPrefix != "/" {
		t.Errorf("PathPrefix = %q", r.PathPrefix)
	}
}

func TestUpstreamAuth_ClientAuthDefaultsToNone(t *testing.T) {
	cfg, err := loadUpstreamAuth(t, `
[[upstream_auth]]
host = "esm.ubuntu.com"
credentials_file = "/etc/x"
`)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.UpstreamAuth[0].ClientAuth; got != "none" {
		t.Errorf("ClientAuth = %q, want none", got)
	}
}

func TestUpstreamAuth_NeitherSwitch(t *testing.T) {
	_, err := loadUpstreamAuth(t, `
[[upstream_auth]]
host = "esm.ubuntu.com"
`)
	wantErr(t, err, "upstream_auth[0]", "client_auth", "credentials_file")
}

func TestUpstreamAuth_BadHost(t *testing.T) {
	for _, h := range []string{"", "https://x.org", "x.org:443", "x.org/", "x.org.", "x org", `^x\\.org$`} {
		_, err := loadUpstreamAuth(t, `
[[upstream_auth]]
host = "`+h+`"
client_auth = "upstream"
`)
		wantErr(t, err, "upstream_auth[0].host")
	}
}

func TestUpstreamAuth_BadPrefix(t *testing.T) {
	for _, p := range []string{"apps/", "/apps", "/a//b/", "/a/../b/", "/a%2f/"} {
		_, err := loadUpstreamAuth(t, `
[[upstream_auth]]
host = "x.org"
path_prefix = "`+p+`"
client_auth = "upstream"
`)
		wantErr(t, err, "upstream_auth[0].path_prefix")
	}
}

func TestUpstreamAuth_BadClientAuth(t *testing.T) {
	_, err := loadUpstreamAuth(t, `
[[upstream_auth]]
host = "x.org"
client_auth = "yes"
`)
	wantErr(t, err, "upstream_auth[0].client_auth", `"none"`, `"upstream"`)
}

func TestUpstreamAuth_Duplicate(t *testing.T) {
	_, err := loadUpstreamAuth(t, `
[[upstream_auth]]
host = "x.org"
path_prefix = "/a/"
client_auth = "upstream"
[[upstream_auth]]
host = "X.org"
path_prefix = "/a/"
client_auth = "upstream"
`)
	wantErr(t, err, "upstream_auth[1]", "duplicate")
}

func TestUpstreamAuth_SameHostTwoPrefixes(t *testing.T) {
	_, err := loadUpstreamAuth(t, `
[[upstream_auth]]
host = "x.org"
path_prefix = "/apps/"
client_auth = "upstream"
[[upstream_auth]]
host = "x.org"
path_prefix = "/infra/"
client_auth = "upstream"
`)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
}

// A rule applies to one upstream port: 443 when port is absent or 0.
func TestUpstreamAuth_PortDefault(t *testing.T) {
	for name, extra := range map[string]string{"absent": "", "zero": "port = 0\n"} {
		cfg, err := loadUpstreamAuth(t, `
[[upstream_auth]]
host = "x.org"
client_auth = "upstream"
`+extra)
		if err != nil {
			t.Fatalf("%s: Load: %v", name, err)
		}
		if got := cfg.UpstreamAuth[0].Port; got != 443 {
			t.Errorf("%s: Port = %d, want 443", name, got)
		}
	}
}

func TestUpstreamAuth_PortExplicit(t *testing.T) {
	cfg, err := loadUpstreamAuth(t, `
[[upstream_auth]]
host = "x.org"
port = 8443
client_auth = "upstream"
`)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.UpstreamAuth[0].Port; got != 8443 {
		t.Errorf("Port = %d, want 8443", got)
	}
}

func TestUpstreamAuth_BadPort(t *testing.T) {
	for _, p := range []string{"-1", "65536", "100000"} {
		_, err := loadUpstreamAuth(t, `
[[upstream_auth]]
host = "x.org"
port = `+p+`
client_auth = "upstream"
`)
		wantErr(t, err, "upstream_auth[0].port", p)
	}
}

// Two rules for one host must name the same port: the cache key has no
// port, so two ports of a host would share cached files.
func TestUpstreamAuth_SameHostTwoPorts(t *testing.T) {
	for name, ports := range map[string][2]string{
		"explicit and explicit": {"port = 8443\n", "port = 9443\n"},
		"default and explicit":  {"", "port = 8443\n"},
	} {
		_, err := loadUpstreamAuth(t, `
[[upstream_auth]]
host = "x.org"
path_prefix = "/apps/"
client_auth = "upstream"
`+ports[0]+`
[[upstream_auth]]
host = "x.org"
path_prefix = "/infra/"
client_auth = "upstream"
`+ports[1])
		if err == nil {
			t.Fatalf("%s: Load accepted two ports for one host", name)
		}
		wantErr(t, err, "upstream_auth[0]", "upstream_auth[1]", `"x.org"`, "port")
	}
}

func TestUpstreamAuth_SameHostSamePort(t *testing.T) {
	for name, c := range map[string]struct{ host2, port1, port2 string }{
		"explicit":               {"x.org", "port = 8443\n", "port = 8443\n"},
		"default and 443":        {"x.org", "", "port = 443\n"},
		"other host, other port": {"y.org", "", "port = 8443\n"},
	} {
		_, err := loadUpstreamAuth(t, `
[[upstream_auth]]
host = "x.org"
path_prefix = "/apps/"
client_auth = "upstream"
`+c.port1+`
[[upstream_auth]]
host = "`+c.host2+`"
path_prefix = "/infra/"
client_auth = "upstream"
`+c.port2)
		if err != nil {
			t.Fatalf("%s: Load: %v", name, err)
		}
	}
}
