package upstreamauth

// AIDEV-NOTE: security-relevant. A rule's credentials_file (apt auth.conf
// format) is loaded here and turned into the Authorization header the fetch
// layer sends upstream. The returned value is a secret: it is never logged,
// never put in an error or in the status output (log lines carry the path
// and the error text only; ParseAuthConf's errors never quote a token). It
// is only ever produced for an https URL whose host is the rule's host and
// whose effective port is the rule's port.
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
// rule's own host and port (EffectivePort equal to r.Port) ever get a
// value. A URL with an Opaque part gets none: net/http would send Opaque,
// not the Path the scope was decided on.
//
// AIDEV-NOTE: security-relevant (final review F1). The port check comes
// before pickEntry on purpose: apt lets a path-less, port-less stanza cover
// every port of its host, but the rule (and the cache key) is for one port.
// HopAuthorization goes through here too, so a redirect hop to another port
// gets nothing even where fetch's sameOrigin would let it through.
func (r *Rule) Authorization(u *url.URL) string {
	if r == nil || u == nil || r.credentialsFile == "" || u.Scheme != "https" ||
		strings.ToLower(u.Hostname()) != r.Host {
		return ""
	}
	if p, ok := EffectivePort(u); !ok || p != r.Port {
		return ""
	}
	if u.Opaque != "" || HasDotDotSegment(u.Path) {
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

// HasDotDotSegment reports a dot-dot path segment: a segment (split on "/"
// and "\\") that is "..", or whose text before its first ";" is ".." (as
// "..;" or "..;x": Tomcat-family servers such as Artifactory and Nexus strip
// ";params" from each segment before resolving the path). It is meant for
// the decoded path (net/url has already turned %2e%2e, %2f, %5c and %3b
// into their characters), which covers a server that decodes once.
//
// What is left to the upstream server: a double-encoded dot or separator
// (%252e%252e, decoded twice by a server), overlong UTF-8 or look-alike
// Unicode dots, "..%00" and ".. " (a trailing NUL or space some servers
// trim). A literal "%" is not refused: real package file names contain one.
//
// AIDEV-NOTE: security-relevant; the one definition, used by
// Rule.Authorization (no credential for such a URL) and by the handler,
// which answers 400 to such a client request on a host that has a rule. A
// rule's path_prefix is matched on the literal request path, so
// "/public/../private/x" is inside a "/public/" rule; the upstream server
// would resolve it to "/private/x" and a client would get, with the
// cache's credentials, a file outside the scope the operator configured.
// apt never requests a ".." segment. A single "." or an empty segment
// ("//") escapes nothing and stays allowed (flat repositories use "./").
// Backslash counts as a separator because some servers treat it as one. Do
// not move this into Match: that is the hot path.
func HasDotDotSegment(p string) bool {
	start := 0
	for i := 0; i <= len(p); i++ {
		if i == len(p) || p[i] == '/' || p[i] == '\\' {
			seg := p[start:i]
			if j := strings.IndexByte(seg, ';'); j >= 0 {
				seg = seg[:j]
			}
			if seg == ".." {
				return true
			}
			start = i + 1
		}
	}
	return false
}

// Authorization implements fetch.Authorizer: the header for u when it falls
// inside a rule's scope on canonicalHost, else "".
func (s *Set) Authorization(canonicalHost string, u *url.URL) string {
	if s == nil || u == nil || u.Scheme != "https" {
		return ""
	}
	return s.Match("https", canonicalHost, u.Path).Authorization(u)
}

// HopAuthorization implements fetch.Authorizer for a same-origin redirect
// hop: the header for hop when hop is in the scope of the same rule as
// first, the URL its fetch started with, re-picked for hop from that rule's
// file (another entry may apply, or none); else "". A first URL that got no
// credential itself (no rule, a dot-dot segment, an Opaque part) gives none.
//
// AIDEV-NOTE: security-relevant (Fix round 1, amendment R2'). Rules differ in
// policy: with both switches on /private/ a client unchecked outside it could
// ask for a URL the upstream redirects, same origin, to /private/y, and a hop
// that took the /private/ rule's credential would serve it protected content
// no check ever passed. So a hop never gains or switches rules; "what a
// direct request for the hop's URL would get" is the wrong test, because a
// direct request would have been checked. Rules are stable pointers, so
// pointer equality is rule identity.
func (s *Set) HopAuthorization(canonicalHost string, first, hop *url.URL) string {
	if s == nil || first == nil || hop == nil || first.Scheme != "https" || hop.Scheme != "https" {
		return ""
	}
	r := s.Match("https", canonicalHost, first.Path)
	if r == nil || r.Authorization(first) == "" {
		return ""
	}
	if s.Match("https", canonicalHost, hop.Path) != r {
		return ""
	}
	return r.Authorization(hop)
}

// pickEntry returns the entry apt would use for u, or nil. The entries are
// already limited to the rule's host and to protocol "" or "https".
//
// AIDEV-NOTE: apt's rule, read from apt-pkg/contrib/netrc.cc (MaybeAddAuth),
// identical in tags 2.8.1, 2.8.2, 2.9.0 and main; the reviewer verified it
// byte-identical at tag 2.8.3 too. apt builds lookfor = host[:port]path (":port" only when the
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
// escaped path because apt compares the raw text. One deliberate looseness:
// apt compares the host case-sensitively, so "machine ESM.ubuntu.com" is
// skipped by apt but usable here (ParseAuthConf lower-cases the host); a
// differently-cased stanza earlier in the file can therefore win here where
// apt would use a later one. The brief's one-line
// summary ("Port empty or equals; Path empty or prefix") differs from apt
// only for the path-with-explicit-port-in-URL case above; apt wins.
func pickEntry(entries []credEntry, u *url.URL) *credEntry {
	port, ok := normPort(u.Port())
	if !ok {
		return nil // a port apt could not hold as a number matches nothing
	}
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
// ok is false for a port that does not fit an int, which must match nothing.
func normPort(p string) (norm string, ok bool) {
	if p == "" {
		return "", true
	}
	n, err := strconv.Atoi(p)
	if err != nil {
		return "", false
	}
	if n == 0 {
		return "", true
	}
	return strconv.Itoa(n), true
}
