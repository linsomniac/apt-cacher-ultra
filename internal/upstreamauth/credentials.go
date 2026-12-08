package upstreamauth

// AIDEV-NOTE: security-relevant. A rule's credentials_file (apt auth.conf
// format) is loaded here and turned into the Authorization header the fetch
// layer sends upstream. The returned value is a secret: it is never logged,
// never put in an error or in the status output (log lines carry the path
// and the error text only; ParseAuthConf's errors never quote a token). It
// is only ever produced for an https URL whose host is the rule's host.
//
// Concurrency: the loaded entries are an immutable snapshot behind an atomic
// pointer, so the hot path (Authorization) takes no lock. The reload check
// runs inside Authorization, at most one stat a second per rule (by the
// injected clock); the one caller that wins reloadMu.TryLock does the stat
// and, when (size, mtime) changed, the re-read, while everyone else keeps
// using the previous snapshot. A failed re-read (unreadable, unparsable, no
// usable entry, deleted, truncated) keeps the last good snapshot and logs
// one WARN per change of the file's state, not one per request.

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// checkInterval is the least time between two stats of a credentials file.
const checkInterval = time.Second

// credEntry is a usable auth.conf entry with its header precomputed.
type credEntry struct {
	Entry
	header string // "Basic " + base64(login:password)
}

func newCredEntry(e Entry) credEntry {
	return credEntry{
		Entry:  e,
		header: "Basic " + base64.StdEncoding.EncodeToString([]byte(e.Login+":"+e.Password)),
	}
}

// credSnapshot is one good load of a credentials file. Immutable.
type credSnapshot struct {
	entries  []credEntry
	loadedAt time.Time
}

// fileSig is the observable state of the credentials file: what a reload
// attempt was made for, so an unchanged bad file is not retried and logged
// again. The zero value means "never seen".
type fileSig struct {
	seen    bool
	statErr bool // the stat itself failed (file deleted, directory unreadable)
	size    int64
	mtime   int64 // unix nano
}

// parseCredentials reads and parses the file and keeps the entries usable
// for host: Host equals it, Protocol is "" or "https". It returns an error
// when there is none, so a file that cannot authenticate the rule is never
// taken for a good load. Errors never contain the file's content.
func parseCredentials(path, host string) ([]credEntry, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		var pe *fs.PathError
		if errors.As(err, &pe) {
			err = pe.Err // the path is reported separately
		}
		return nil, err
	}
	all, err := ParseAuthConf(data)
	if err != nil {
		return nil, err
	}
	var out []credEntry
	for _, e := range all {
		if e.Host == host && (e.Protocol == "" || e.Protocol == "https") {
			out = append(out, newCredEntry(e))
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no usable entry for host %q (needs machine [https://]%s...)", host, host)
	}
	return out, nil
}

func sigOf(st os.FileInfo) fileSig {
	return fileSig{seen: true, size: st.Size(), mtime: st.ModTime().UnixNano()}
}

// loadInitial is the startup read: any failure is an error for New.
func (r *Rule) loadInitial() error {
	if r.credentialsFile == "" {
		return nil
	}
	st, err := os.Stat(r.credentialsFile)
	if err != nil {
		var pe *fs.PathError
		if errors.As(err, &pe) {
			err = pe.Err
		}
		return err
	}
	entries, err := parseCredentials(r.credentialsFile, r.Host)
	if err != nil {
		return err
	}
	now := r.now()
	r.creds.Store(&credSnapshot{entries: entries, loadedAt: now})
	r.seen = sigOf(st)
	r.nextCheck.Store(now.Add(checkInterval).UnixNano())
	return nil
}

// maybeReload re-reads the credentials file when its (size, mtime) changed,
// checking at most once per checkInterval. See the file's AIDEV-NOTE.
func (r *Rule) maybeReload() {
	now := r.now()
	if now.UnixNano() < r.nextCheck.Load() || !r.reloadMu.TryLock() {
		return
	}
	defer r.reloadMu.Unlock()
	if now.UnixNano() < r.nextCheck.Load() {
		return // another caller checked while we waited for the lock
	}
	r.nextCheck.Store(now.Add(checkInterval).UnixNano())

	var sig fileSig
	st, err := os.Stat(r.credentialsFile)
	if err != nil {
		sig = fileSig{seen: true, statErr: true}
	} else {
		sig = sigOf(st)
	}
	if sig == r.seen {
		return
	}
	r.seen = sig // taken before the read: a change during it is seen next time
	if err != nil {
		var pe *fs.PathError
		if errors.As(err, &pe) {
			err = pe.Err
		}
		r.logger.Warn("upstream_auth_credentials_reload_failed", "path", r.credentialsFile, "err", err.Error())
		return
	}
	entries, err := parseCredentials(r.credentialsFile, r.Host)
	if err != nil {
		r.logger.Warn("upstream_auth_credentials_reload_failed", "path", r.credentialsFile, "err", err.Error())
		return
	}
	r.creds.Store(&credSnapshot{entries: entries, loadedAt: now})
	r.logger.Info("upstream_auth_credentials_reloaded", "path", r.credentialsFile)
}

// Authorization returns the header value apt would send for u under this
// rule's credentials file ("Basic " + base64(login + ":" + password)), or ""
// when the rule has no file or no entry matches u. Only https URLs for the
// rule's own host ever get a value.
func (r *Rule) Authorization(u *url.URL) string {
	if r == nil || u == nil || r.credentialsFile == "" || u.Scheme != "https" ||
		strings.ToLower(u.Hostname()) != r.Host {
		return ""
	}
	r.maybeReload()
	c := r.creds.Load()
	if c == nil {
		return ""
	}
	if e := pickEntry(c.entries, u); e != nil {
		return e.header
	}
	return ""
}

// Authorization implements fetch.Authorizer: the header for u when it falls
// inside a rule's scope on canonicalHost, else "".
func (s *Set) Authorization(canonicalHost string, u *url.URL) string {
	if s == nil || u == nil || u.Scheme != "https" {
		return ""
	}
	return s.Match("https", canonicalHost, u.Path).Authorization(u)
}

// pickEntry returns the entry apt would use for u, or nil. The entries are
// already limited to the rule's host and to protocol "" or "https".
//
// AIDEV-NOTE: apt's rule, read from apt-pkg/contrib/netrc.cc (MaybeAddAuth),
// identical in tags 2.8.1, 2.8.2, 2.9.0 and main (the 2.8.3 tag itself was
// not reachable when this was written: salsa returned 503 and the mirror has
// no such tag). apt builds lookfor = host[:port]path (":port" only when the
// URL names a non-zero port; path is the URL's path as written) and for each
// `machine` token (protocol already checked) says:
//   - token without "/": a match when the URL has a port and the token is
//     exactly the host (an entry without port covers any port), else when the
//     token equals host[:port] exactly (so an entry with a port does not
//     cover a URL without one, and ports must be equal).
//   - token with "/": a match when lookfor starts with the token, as a plain
//     string prefix (no segment boundary: "/apps" covers "/apps2/x"). Host
//     and port come before the first "/", so an entry with a path needs the
//     same port text as the URL: an entry WITHOUT a port and with a path does
//     NOT cover a URL with a port (unlike the port-less, path-less entry).
//     Port equality is therefore "entry port == url port" there.
//
// The FIRST matching entry in file order wins (apt returns at the next
// `machine` token); there is no longest-prefix choice. We compare the URL's
// escaped path because apt compares the raw text. The brief's one-line
// summary ("Port empty or equals; Path empty or prefix") differs from apt
// only for the path-with-explicit-port-in-URL case above; apt wins.
func pickEntry(entries []credEntry, u *url.URL) *credEntry {
	port := normPort(u.Port())
	path := u.EscapedPath()
	for i := range entries {
		e := &entries[i]
		if e.Path == "" {
			if e.Port == "" || e.Port == port {
				return e
			}
			continue
		}
		if e.Port == port && strings.HasPrefix(path, e.Path) {
			return e
		}
	}
	return nil
}

// normPort writes a URL port as apt prints it: without leading zeros, and
// "" for none or 0 (apt stores the port as an int, 0 meaning unset).
func normPort(p string) string {
	n, err := strconv.Atoi(p)
	if err != nil || n == 0 {
		return ""
	}
	return strconv.Itoa(n)
}
