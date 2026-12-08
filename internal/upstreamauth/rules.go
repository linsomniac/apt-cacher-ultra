// Package upstreamauth holds the [[upstream_auth]] rule set and the scope
// lookup the handler, fetch layer, freshness and admin status share.
//
// AIDEV-NOTE: security-relevant. Scope is decided here and nowhere else:
// exact lower-case host, https only, path prefix on a segment boundary.
// Callers pass the canonical host; a mixed-case or suffix-lookalike host
// must not match, or a credential could go to a host the operator never
// named. Every method is safe on a nil receiver and cheap with no rules,
// because the hot paths call them unconditionally.
package upstreamauth

import (
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/linsomniac/apt-cacher-ultra/internal/config"
)

// Rule is one configured [[upstream_auth]] entry. Fields set at New time
// are immutable; the rejection time is atomic.
type Rule struct {
	Host       string
	PathPrefix string
	ClientAuth bool // switch 1: pass the client's Authorization through

	credentialsFile string

	// Credentials state (credentials.go); unused when credentialsFile is "".
	logger    *slog.Logger
	now       func() time.Time
	creds     atomic.Pointer[credSnapshot] // last good load; nil without a file
	nextCheck atomic.Int64                 // unix nano before which no stat is made
	reloadMu  sync.Mutex                   // one checker at a time; guards seen
	seen      fileSig                      // file state the last load attempt saw

	// rejectedNano is the unix-nano time of the last upstream rejection;
	// 0 means never.
	rejectedNano atomic.Int64
}

// RuleStatus is the admin-status view of a rule. It never carries
// credential material.
type RuleStatus struct {
	Host        string `json:"host"`
	PathPrefix  string `json:"path_prefix"`
	ClientAuth  bool   `json:"client_auth"`
	Credentials bool   `json:"credentials"`
	// CredentialsLoadedAt is the last good load of credentials_file; nil
	// when the rule has none. Never the file's path or content.
	CredentialsLoadedAt *time.Time `json:"credentials_loaded_at,omitempty"`
	LastRejectedAt      *time.Time `json:"last_rejected_at,omitempty"`
}

// HasCredentials reports whether credentials_file is configured.
func (r *Rule) HasCredentials() bool {
	return r != nil && r.credentialsFile != ""
}

// ClientOnly reports a rule that forwards client credentials and has none
// of its own.
func (r *Rule) ClientOnly() bool {
	return r != nil && r.ClientAuth && !r.HasCredentials()
}

// NoteRejected records that upstream rejected a request in this scope.
func (r *Rule) NoteRejected(at time.Time) {
	if r == nil {
		return
	}
	r.rejectedNano.Store(at.UnixNano())
}

// Status returns a snapshot of the rule for the admin status output.
func (r *Rule) Status() RuleStatus {
	if r == nil {
		return RuleStatus{}
	}
	st := RuleStatus{
		Host:        r.Host,
		PathPrefix:  r.PathPrefix,
		ClientAuth:  r.ClientAuth,
		Credentials: r.HasCredentials(),
	}
	if c := r.creds.Load(); c != nil {
		t := c.loadedAt.UTC()
		st.CredentialsLoadedAt = &t
	}
	if n := r.rejectedNano.Load(); n != 0 {
		t := time.Unix(0, n).UTC()
		st.LastRejectedAt = &t
	}
	return st
}

// Set is an immutable collection of rules grouped by host, each group
// ordered longest prefix first.
type Set struct {
	byHost map[string][]*Rule
	all    []*Rule // configuration order, for Status
}

// Options are the injectable parts of NewWithOptions; the zero value is
// production behaviour.
type Options struct {
	Logger *slog.Logger     // nil discards
	Now    func() time.Time // nil is time.Now
}

// New is NewWithOptions with default options.
func New(rules []config.UpstreamAuthRule) (*Set, error) {
	return NewWithOptions(rules, Options{})
}

// NewWithOptions builds a Set from validated config rules. It reads the
// credentials_file of each rule that has one (and only those: with no such
// rule it touches no file). It rejects rules the config loader would
// already have refused, so a hand-built slice cannot widen a scope.
func NewWithOptions(rules []config.UpstreamAuthRule, o Options) (*Set, error) {
	logger, now := o.Logger, o.Now
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if now == nil {
		now = time.Now
	}
	s := &Set{byHost: make(map[string][]*Rule, len(rules))}
	for i, cr := range rules {
		if cr.Host == "" || cr.Host != strings.ToLower(cr.Host) {
			return nil, fmt.Errorf("upstream_auth[%d]: host %q must be non-empty and lower-case", i, cr.Host)
		}
		if len(cr.PathPrefix) == 0 || cr.PathPrefix[0] != '/' || cr.PathPrefix[len(cr.PathPrefix)-1] != '/' {
			return nil, fmt.Errorf("upstream_auth[%d]: path_prefix %q must start and end with /", i, cr.PathPrefix)
		}
		var clientAuth bool
		switch cr.ClientAuth {
		case "upstream":
			clientAuth = true
		case "none", "":
		default:
			return nil, fmt.Errorf("upstream_auth[%d]: client_auth %q must be none or upstream", i, cr.ClientAuth)
		}
		r := &Rule{
			Host:            cr.Host,
			PathPrefix:      cr.PathPrefix,
			ClientAuth:      clientAuth,
			credentialsFile: cr.CredentialsFile,
			logger:          logger,
			now:             now,
		}
		if err := r.loadInitial(); err != nil {
			return nil, fmt.Errorf("upstream_auth[%d].credentials_file %q: %w", i, cr.CredentialsFile, err)
		}
		s.byHost[r.Host] = append(s.byHost[r.Host], r)
		s.all = append(s.all, r)
	}
	for _, g := range s.byHost {
		sort.SliceStable(g, func(a, b int) bool { return len(g[a].PathPrefix) > len(g[b].PathPrefix) })
	}
	return s, nil
}

// Match returns the rule whose scope contains the request, longest prefix
// first, or nil. Only https is ever in scope. host must be the canonical
// lower-case host.
func (s *Set) Match(scheme, host, path string) *Rule {
	if s == nil || len(s.byHost) == 0 || scheme != "https" {
		return nil
	}
	for _, r := range s.byHost[host] {
		// PathPrefix ends in "/", so HasPrefix is a segment boundary.
		if strings.HasPrefix(path, r.PathPrefix) {
			return r
		}
	}
	return nil
}

// HostHasClientAuth reports whether any rule for the host forwards client
// credentials. Only https hosts qualify.
func (s *Set) HostHasClientAuth(scheme, host string) bool {
	if s == nil || len(s.byHost) == 0 || scheme != "https" {
		return false
	}
	for _, r := range s.byHost[host] {
		if r.ClientAuth {
			return true
		}
	}
	return false
}

// HostHasRule reports whether any rule, of either switch, names the host.
// Only https hosts qualify; host must be the canonical lower-case host, as
// for Match and HostHasClientAuth.
func (s *Set) HostHasRule(scheme, host string) bool {
	if s == nil || len(s.byHost) == 0 || scheme != "https" {
		return false
	}
	return len(s.byHost[host]) > 0
}

// Status lists every rule in configuration order.
func (s *Set) Status() []RuleStatus {
	if s == nil {
		return nil
	}
	out := make([]RuleStatus, 0, len(s.all))
	for _, r := range s.all {
		out = append(out, r.Status())
	}
	return out
}
