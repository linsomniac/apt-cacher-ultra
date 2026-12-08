package upstreamauth

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseAuthConf_ProClientFile(t *testing.T) {
	in := "machine esm.ubuntu.com/apps/ubuntu/ login bearer password AbC123  # ubuntu-pro-client\n" +
		"machine esm.ubuntu.com/infra/ubuntu/ login bearer password XyZ789  # ubuntu-pro-client\n"
	got, err := ParseAuthConf([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	want := []Entry{
		{Host: "esm.ubuntu.com", Path: "/apps/ubuntu/", Login: "bearer", Password: "AbC123"},
		{Host: "esm.ubuntu.com", Path: "/infra/ubuntu/", Login: "bearer", Password: "XyZ789"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestParseAuthConf_Layouts(t *testing.T) {
	want := []Entry{
		{Host: "a.example", Login: "u1", Password: "p1"},
		{Host: "b.example", Path: "/x", Login: "u2", Password: "p2"},
	}
	cases := map[string]string{
		"one line":     "machine a.example login u1 password p1\nmachine b.example/x login u2 password p2\n",
		"split":        "machine a.example\nlogin u1\npassword\np1\nmachine\nb.example/x login\nu2 password p2",
		"tabs":         "machine\ta.example\tlogin\tu1\tpassword\tp1\nmachine\tb.example/x\tlogin u2\t password p2\n",
		"crlf":         "machine a.example login u1 password p1\r\nmachine b.example/x login u2 password p2\r\n",
		"blank":        "\n\nmachine a.example login u1 password p1\n\n\nmachine b.example/x login u2 password p2\n\n",
		"comment line": "# header\nmachine a.example login u1 password p1\n  # another\nmachine b.example/x login u2 password p2 # trailing\n",
		"login last":   "machine a.example password p1 login u1\nmachine b.example/x password p2 login u2\n",
		"upper host":   "machine A.Example login u1 password p1\nmachine B.EXAMPLE/x login u2 password p2\n",
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := ParseAuthConf([]byte(in))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("got %+v, want %+v", got, want)
			}
		})
	}
}

func TestParseAuthConf_HashInsideValues(t *testing.T) {
	// apt has no comment syntax: a # inside a token, or a value that starts
	// with #, is part of the value.
	got, err := ParseAuthConf([]byte("machine h.example login u#1 password #p#w\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Login != "u#1" || got[0].Password != "#p#w" {
		t.Fatalf("got %+v", got)
	}
}

func TestParseAuthConf_CaseOnlyHostFolded(t *testing.T) {
	got, err := ParseAuthConf([]byte("machine HTTPS://Ex.org:8443/Repo/X login UsEr password PaSs\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := []Entry{{Protocol: "HTTPS", Host: "ex.org", Port: "8443", Path: "/Repo/X", Login: "UsEr", Password: "PaSs"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestParseAuthConf_ProtocolAndPort(t *testing.T) {
	got, err := ParseAuthConf([]byte("machine https://example.org:8443/repo login u password p\nmachine http://example.org login u password p\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := []Entry{
		{Protocol: "https", Host: "example.org", Port: "8443", Path: "/repo", Login: "u", Password: "p"},
		{Protocol: "http", Host: "example.org", Login: "u", Password: "p"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestParseAuthConf_NoLogin(t *testing.T) {
	// apt accepts a password without a login.
	got, err := ParseAuthConf([]byte("machine h.example password tok\n"))
	if err != nil || len(got) != 1 || got[0].Login != "" || got[0].Password != "tok" {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestParseAuthConf_Errors(t *testing.T) {
	cases := []struct {
		name, in, line string
	}{
		{"no password", "machine x.org login u", "line 1"},
		{"no password, next machine", "machine x.org login u\nmachine y.org login u password p\n", "line 1"},
		{"bare machine", "machine", "line 1"},
		{"unknown token", "frobnicate x", "line 1"},
		{"unknown token in entry", "machine x.org login u password p\nfoo bar\n", "line 2"},
		{"default", "default login u password p", "line 1"},
		{"login before machine", "login u password p", "line 1"},
		{"machine without host", "\nmachine https:// login u password p", "line 2"},
		{"machine path only", "machine /foo login u password p", "line 1"},
		{"bad port", "machine x.org:ab login u password p", "line 1"},
		{"empty port", "machine x.org: login u password p", "line 1"},
		{"ipv6", "machine [::1]:8443 login u password p", "line 1"},
		{"userinfo", "machine u@x.org login u password p", "line 1"},
		{"login missing value", "machine x.org password p login", "line 1"},
		{"duplicate password", "machine x.org password p\npassword q\n", "line 2"},
		{"duplicate login", "machine x.org login a login b password p", "line 1"},
		{"empty protocol", "machine :// login u password p", "line 1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := ParseAuthConf([]byte(c.in))
			if err == nil {
				t.Fatalf("no error, entries %+v", got)
			}
			if !strings.Contains(err.Error(), c.line) {
				t.Fatalf("error %q does not name %s", err, c.line)
			}
		})
	}
}

func TestParseAuthConf_ErrorsDoNotQuoteSecrets(t *testing.T) {
	ins := []string{
		"machine x.org login SECRETLOGIN password SECRETPASS bogus-SECRETTOKEN",
		"machine x.org login SECRETLOGIN login SECRETLOGIN2 password SECRETPASS",
		"machine x.org login SECRETLOGIN password SECRETPASS password SECRETPASS2",
		"machine x.org:SECRETPORT login SECRETLOGIN password SECRETPASS",
		"machine SECRETLOGIN@x.org login SECRETLOGIN password SECRETPASS",
		"machine x.org login SECRETLOGIN",
		"SECRETLOGIN SECRETPASS",
	}
	for _, in := range ins {
		_, err := ParseAuthConf([]byte(in))
		if err == nil {
			t.Fatalf("%q: no error", in)
		}
		if strings.Contains(err.Error(), "SECRET") {
			t.Fatalf("%q: error quotes a token: %v", in, err)
		}
	}
}

// Comments that contain keywords: a "#" where a keyword is expected ends the
// line, so nothing after it is read, whatever it says.
func TestParseAuthConf_CommentsContainingKeywords(t *testing.T) {
	got, err := ParseAuthConf([]byte("machine a.example login u password p # machine b.example login v password q\n"))
	if err != nil || len(got) != 1 || got[0].Host != "a.example" || got[0].Login != "u" || got[0].Password != "p" {
		t.Fatalf("machine in comment: got %+v, %v", got, err)
	}
	got, err = ParseAuthConf([]byte("machine a.example login u password p # login evil\n"))
	if err != nil || len(got) != 1 || got[0].Login != "u" {
		t.Fatalf("login in comment: got %+v, %v", got, err)
	}
	if got, err := ParseAuthConf([]byte("machine a.example login u # password x\n")); err == nil {
		t.Fatalf("password only in a comment: no error, entries %+v", got)
	}
}

func TestParseAuthConf_BadProtocolAndHost(t *testing.T) {
	for name, in := range map[string]string{
		"slash in protocol":    "machine x.org/a://b login u password p",
		"underscore protocol":  "machine ht_tps://x.org login u password p",
		"colon in protocol":    "machine a:b://x.org login u password p",
		"non-ascii host":       "machine h\u00f6st.example login u password p",
		"non-ascii host, path": "machine h\u00f6st.example/x login u password p",
	} {
		t.Run(name, func(t *testing.T) {
			got, err := ParseAuthConf([]byte(in))
			if err == nil {
				t.Fatalf("no error, entries %+v", got)
			}
			if !strings.Contains(err.Error(), "line 1") {
				t.Fatalf("error %q does not name line 1", err)
			}
		})
	}
	for _, in := range []string{
		"machine https://x.org login u password p",
		"machine tor+https://x.org login u password p",
		"machine a.b-c+d://x.org login u password p",
	} {
		if _, err := ParseAuthConf([]byte(in)); err != nil {
			t.Errorf("%q: %v", in, err)
		}
	}
}

func TestParseAuthConf_Empty(t *testing.T) {
	for _, in := range []string{"", "\n", "  \n\t\n", "# only a comment\n"} {
		got, err := ParseAuthConf([]byte(in))
		if err != nil || len(got) != 0 {
			t.Fatalf("%q: got %+v, %v", in, got, err)
		}
	}
}
