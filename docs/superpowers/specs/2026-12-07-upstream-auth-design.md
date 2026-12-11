# Authenticated upstream repositories

Date: 2026-12-07. Issue: #37 ("Add authorization_passthrough to forward
client Authorization"). Base: `main` 2589441 (1.1.0-rc5). Status: draft,
read once by a builder-check reviewer (its findings are worked in),
approved by the maintainer 2026-12-07 (both phases, on a branch).
Plan: `docs/superpowers/plans/2026-12-07-upstream-auth.md`.

## Why

A user with Ubuntu Pro clients and `tls_mitm` enabled cannot install ESM
packages through the cache. `apt` sends `Authorization: Basic …` on every
request to `esm.ubuntu.com`, inside the TLS tunnel, and the cache receives
it. The cache then builds its own upstream request from nothing
(`internal/fetch`, `doAttempt` and `Conditional`: a User-Agent and
validators only), so upstream answers 401 and the client gets that.

The issue asks for a switch that forwards the header on a miss. That alone
is not enough, for three reasons found in the code:

1. **A hit never asks upstream.** Once a protected file is cached, every
   client that can reach the cache gets it, with or without credentials.
   Which credential the cache sends and who may be served are two
   questions.
2. **Most upstream requests have no client.** Freshness checks, adoption
   members, hot prefetch, index recovery and repairs (about 15 call sites
   in `internal/freshness` and `internal/handler`) run on their own.
3. **401 and 403 mean "absent" today.** `freshness.classify` (probe.go)
   sends 401/403 to `classAbsent`; an anchorless refresh can delete a
   cached `InRelease` or `Release` that answers 401/403. A missing or
   expired credential must never take that path.

## Facts this design rests on

Checked on 2026-12-07; sources in the issue's research notes.

- `apt` sends `auth.conf` credentials before any challenge, on every
  request (`methods/http.cc`, `SendReq`), as `Authorization: Basic`. Since
  apt 1.9.5 only for `https` and `tor+https` unless the `machine` entry
  names the protocol.
- With an HTTP proxy and an `https://` source, apt sends `CONNECT` and the
  header travels inside TLS. The MITM path sees it; no other inbound mode
  does for a modern apt.
- `esm.ubuntu.com` serves `dists/` to anyone and protects `pool/`:
  `InRelease` and `Packages.gz` answer 200 without credentials, `pool/`
  answers `401` with `WWW-Authenticate: Basic realm="APT mirror"`, to GET
  and to HEAD (probed for `apps`, `infra`, `fips`).
- Ubuntu Pro Client writes one line per service to
  `/etc/apt/auth.conf.d/90ubuntu-advantage` (mode 0600):
  `machine esm.ubuntu.com/apps/ubuntu/ login bearer password <token>`.
  The token is a per-service resource token. Its lifetime and rotation are
  not documented anywhere we found. The design must not assume it is
  long-lived.
- Other private repositories (Launchpad private PPAs, GitLab's Debian
  registry, Artifactory) protect their indexes too. Some answer 404, not
  401, to a client that is not allowed.
- Canonical's terms restrict which systems use ESM, not proxies or caches.
  The maintainer's ruling (2026-12-07): the cache does not police this.
  Whoever runs the cache and its clients owns compliance.

## Goals

- An Ubuntu Pro client installs ESM packages through the MITM path, and
  the `.deb` files are cached.
- A cache operator can instead give the cache its own credentials, for
  clients that cannot send any (mirror mode, plain-http proxy mode) and
  for repositories that protect their indexes.
- Everything is off by default. A cache with no rule configured behaves
  exactly as 1.1.0-rc5 does.

## Non-goals

- Authenticating clients to the cache itself (proxy authentication).
- Token-exchange schemes (a Bearer challenge that points at a token
  service). Only a header the cache can send as it is.
- Finding protected repositories by itself. Scopes are configured.
- Remembering the result of a client check. Every request is checked
  (measure first; a memo is a later change if the cost shows).
- Enforcing licence terms.
- Credentials over plain `http://` to upstream.
- A database schema change. None is needed; migrations stay untouched.

## Anti-goals

Any of these is a failure, even if ESM installs work:

- A client's header is written to disk, logged, shown in the admin
  pages, or used for any request other than that client's own.
- A credential is sent over plaintext, to another host, or after a
  redirect to another host.
- A 401 or 403 caused by missing or expired credentials deletes cached
  data, marks an anchor absent, or changes a suite's form.
- A request to a repository with no rule behaves differently than
  before, or costs measurably more.

## Approaches

**A. The cache holds the credentials.** A rule points at a credentials
file; the fetch layer adds the header to every request the cache makes.
Covers background work and every client mode. The operator must get a
token onto the cache host and keep it current (the Pro file is root-only,
the token lifetime unknown), and every client is then served.

**B. Forward client headers and remember them for background work.** The
issue's request plus stored headers. No configuration. Rejected: one
user's token is used for other users' fetches, the cache stores secrets
it does not own, and a hit still skips upstream's access check.

**C. Two independent switches per repository rule.** Chosen by the
maintainer on 2026-12-07. (1) Check each client request with upstream
using that client's own header, never stored. (2) The cache's own
credentials file, as in A. Either or both.

C was chosen because switch 1 alone closes the issue for ESM with no
secret on the cache host and follows token rotation by itself, and switch
2 covers what switch 1 cannot.

## Design

### The rule

A new repeated table. The issue proposed a key under `[tls_mitm]`; the
feature is not specific to MITM, so it gets its own table.

```toml
[[upstream_auth]]
host = "esm.ubuntu.com"       # canonical host, after remap; exact match
path_prefix = "/"             # optional; default "/"
client_auth = "upstream"      # switch 1: "none" (default) or "upstream"
credentials_file = ""         # switch 2: path to an apt auth.conf file
```

- `host` is a literal hostname, compared lower-case and exactly. Not a
  regex: an unanchored pattern here would send credentials to the wrong
  host.
- `path_prefix` starts and ends with `/` and matches whole path segments.
- A request is **in scope** of a rule when its canonical scheme is
  `https`, its canonical host equals `host` and its path starts with
  `path_prefix`. Among several rules for one host the longest prefix
  wins. Two rules with the same host and prefix are a config error.
- A rule with neither switch on is a config error.
- A request to the same host over canonical `http` is out of scope and is
  handled as today. Its cache rows are separate (the cache key includes
  the scheme), so it can only ever hold what upstream gives anyone.

With no `[[upstream_auth]]` table, the only added work per request is one
lookup in an empty rule list.

### Switch 1: the client check

For a request in scope of a rule with `client_auth = "upstream"`, the
handler asks upstream before doing anything else with the request: after
the URL is parsed, before anchor revalidation, the flip barrier, the hit
path and the miss path. It applies to GET and HEAD.

**The question.** One `HEAD` of the request's upstream URL, with the
cache's User-Agent and the client's `Authorization` header copied as it
is (any scheme: Basic, Bearer). A client that sent none is checked
without one. The check follows a redirect only while it stays on the
same scheme, host and port (amended 2026-12-08, below). It goes through
the fetch layer's existing protections: the host allowlist, the deny
ranges at dial time, `upstream.proxy`, the unreachable-host fast fail.

**The answer.**

| Upstream answers | The cache does |
|---|---|
| 2xx or 304 | goes on with the request as for any other |
| a redirect (301, 302, 303, 307, 308) to the same scheme, host and port | asks again at its target with the same header, at most five in a row; this table applies to that answer |
| a redirect to another host name | does not follow it; goes on with the request as for a 2xx |
| a redirect to the same host name on another scheme or port | answers 502 with `Retry-After`: the header must not go there, and it is no hand-off to another host |
| 401 or 403 | answers the same status, with upstream's `WWW-Authenticate` |
| any other 4xx | answers that status |
| 5xx, no answer, timeout | answers 502 with `Retry-After`, as for an unreachable upstream |
| a redirect that cannot be followed (no usable `Location`, a sixth in a row), any other 3xx | answers 502 with `Retry-After` |
| 405 or 501 (no HEAD) | asks again with `GET` and `Range: bytes=0-0`, body not read, redirects as above; 200, 206 and 416 go on, the rest as above |

A check the cache itself cannot send is answered as the miss path
answers the same failure today (`respondError`): a target in the deny
ranges 403, a proxy that wants authentication, a host in its unreachable
cooldown and every other transport failure 502. A host the upstream
allowlist refuses cannot be in a rule: that is a config error at start.

The rule in one sentence: **in a checked scope the cache serves a client
only what upstream would serve that client now.** A file the cache holds
but upstream answers 404 for is not served. That costs a little of the
cache's usual forgiveness (a superseded `.deb` already removed upstream),
and it is the only rule that also holds for upstreams that answer 404 to
a client they do not allow. (Maintainer: this is the design's own call;
the alternative is to refuse only on 401/403.)

A redirect to another host counts as "yes" because the origin made its
decision by issuing it, and following it with HEAD breaks on signed
object-store URLs, which are signed for GET.

**Amended 2026-12-08 (maintainer's decision after the final review).**
The first version counted every 3xx as "yes" and followed none. That
trusted a server that redirects before it authenticates (nginx runs its
rewrite phase before its access phase): an unauthorized client got a
cached file, and in a rule with both switches a download made with the
cache's credentials. A redirect that stays on the origin is now followed
with the client's header and its target's answer is judged; the header
would go to that origin on the download anyway. A redirect to the same
host name on another scheme or port fails the check (502): it cannot be
followed with the header, and it is the redirect a server behind a
TLS-terminating load balancer builds from its own listener, before it
authenticates (found by the review of this amendment). What remains a
limit: a redirect to another host name, and a 200 for an unauthorized
request, still count as "yes".

Nothing is served stale in a checked scope while the check cannot be
made. That is the price of the check; an operator who wants the cache to
serve through an upstream outage uses switch 2 alone.

**What the header is used for.** Exactly two things, both inside that
client's request:

1. the check;
2. when the rule has no `credentials_file`: the handler's own download of
   that request's URL (the miss path, a snapshot member's recovery fetch,
   the conditional check of a cached copy in revalidate_file.go).

It is never stored, never put in a log line or an error string, never
used by `internal/freshness` or any other background work. With several
clients waiting on one download (singleflight), the leader's header is
the one sent; every waiter passed its own check first.

**Amended 2026-12-08 (maintainer's decision).** As first built, a waiter
received the leader's result whatever it was, so a client with valid
credentials got a 401 when the leader's credential was revoked between
its check and the download. Now, in a rule without `credentials_file`, a
waiter that receives a 401 or 403 from a download it did not lead repeats
the download once as a new singleflight call: waiters that retry together
coalesce again and one of them leads with its own header. Other failures
stay shared, and so does a refusal in a rule with `credentials_file` (the
download carries the cache's credentials, the same for every client). The
retry names the call it retries (`sfGroup.DoAfter`), so it cannot be
handed that call's result again while its leader has not yet removed it
from the map. Not covered: the `InRelease` fetched for a `Release` or
`Release.gpg` request of an inline snapshot whose pool file is missing
(its waiters share the 502); a second refusal in the same window (the
retry joined a download that was refused for another client's header);
and a waiter whose strict-mode retry, after waiting for an adoption,
joins a refused download (the check for a refused share runs before that
wait, not after it). A waiter whose client left gets no retry.

A request with more than one `Authorization` header, or one over 8 KiB,
is refused with 400. A client's `Authorization` header for a host with
no rule is dropped, as today.

**Concurrency and time.** Checks have their own per-host limit, the size
of `upstream.max_concurrent_per_host`, separate from the download slots,
so long downloads cannot hold up checks. One check has a deadline built
from the existing upstream timeouts; no new timeout setting.

**Metadata in a scope without credentials.** With switch 1 alone, the
cache's own requests are anonymous. For ESM that is enough: the indexes
are public, the suite is adopted as any other, and from then on it is
served from its snapshot. For a repository that protects its indexes the
adoption can never succeed, and a cached `InRelease` would go stale
without anyone noticing. So, in a rule with `client_auth = "upstream"`
and no `credentials_file`:

- metadata of a suite that has no adopted snapshot is not served from
  the cache as it is. Every request for it is answered from a conditional
  download sent with that client's header: 304 serves the cached copy,
  200 stores and serves the new file, a 4xx is passed on. This applies to
  anchors (`InRelease`, `Release`, `Release.gpg`) and to every other
  metadata file alike;
- hot prefetch does not try to warm package files in that scope.

This is new behaviour, not an existing hook. Today only a file that is
neither metadata nor immutable is checked before it is served
(`proxy.Request.Revalidate`, `copyToCheck` in revalidate_file.go, called
from `tryURLPathHit`), and an anchor's `revalidateAnchor` runs a
freshness check that carries no client header. The way to build it is to
widen `copyToCheck`'s condition so these metadata hits also hand their
cached copy to the miss path. That keeps the one download path the
AIDEV-NOTE in revalidate_file.go asks for: singleflight, the host slots
and the storing code apply unchanged. `revalidateAnchor` may still run
first and end "needs credentials"; the answer the client gets must come
from the conditional download.

It is a rule about configuration and snapshot state, not a learned flag:
nothing to get stuck. Package files are cached as usual.

**Serving by content hash.** The by-hash fallback
(`tryByHashContentAddressed`) serves any pool blob the host has fetched.
Two cases, both closed:

- Inside a checked scope the check comes first, and it asks upstream for
  the very URL the client named. A client allowed for `/apps/` that asks
  for `/apps/…/by-hash/SHA256/<hash of an /infra/ file>` is refused,
  because upstream has no such file there and the check goes on only for
  2xx, 304 and a redirect to another host.
- On a host that has a `client_auth` rule, a request outside every such
  rule's scope does not get the fallback at all, so a checked scope's
  files cannot be reached through an unchecked path on the same host.

Host-level provenance (`HostHasBlob`) therefore stays as it is.

### Switch 2: the cache's own credentials

`credentials_file` names a file in apt's `auth.conf` format, so an
operator can copy `90ubuntu-advantage` unchanged:

```
machine esm.ubuntu.com/apps/ubuntu/ login bearer password <token>
machine esm.ubuntu.com/infra/ubuntu/ login bearer password <token>
```

- For a request in scope, the cache picks the entry apt would pick for
  that URL (apt's matching: host equal, optional port, path as a prefix,
  file order) and sends what apt would send. The bytes on the wire are
  proven equal to real apt's in a test.
- Entries for another host are ignored. Entries that name a protocol
  other than `https` are ignored. A credential only ever goes to the
  rule's own host.
- The header is added in the fetch layer, to every request the cache
  makes in scope: client misses, freshness, adoption, hot prefetch,
  recovery. With both switches on, downloads use the cache's credentials
  and the client's header is used for the check only.
- The file is read at start. Unreadable, unparsable, or without an entry
  for the rule's host: the daemon does not start, like any other config
  error. Afterwards it is read again when its size or modification time
  changes (the admin htpasswd file's convention, `internal/admin/auth.go`);
  a failed re-read keeps the last good credentials and logs a WARN.
- Switch 2 alone serves every client that can reach the cache. The
  documentation says so once, plainly, with the licence point for ESM.
  Nothing enforces it.

### Sending rules, both switches

- Only to an `https` upstream URL whose host is the rule's.
- On a redirect the header is removed unless the new URL has the same
  scheme (`https`), host and port. (Go's client keeps it for subdomains;
  that is not strict enough.)
- Never to `upstream.proxy` itself; an `https` upstream through the proxy
  is a `CONNECT` tunnel.

### 401 and 403 inside a scope

For the cache's own requests in scope of any rule, a 401 or 403 is "needs
credentials", never "absent":

- `freshness.classify` returns unknown for it. The check fails and backs
  off as any failed check does. Nothing is deleted, no refusal state
  `anchor_absent` is recorded, no form changes.
- The anchorless refresh does not delete a cached anchor for it.
- An adoption member's 401/403 stays fatal, as today.
- It is visible: a log line that names the scope and says which switch is
  missing or that the configured credentials were refused (at most one a
  minute per scope, `observability.LogLimiter`), a counter, and the
  rule's entry in the status output (when it was last refused). The
  suite's own entry is not changed: that would need a schema change.

Outside every scope, 401 and 403 keep today's meaning.

A known limit, accepted: some upstreams answer 404, not 401, to a
request without credentials. To the cache's own anonymous request that
is a real "absent", and it is treated as one, inside a scope too:
calling it unknown would hide real removals. With switch 1 alone on such
a repository, the suite is never adopted, a cached anchor may be deleted
and the suite marked absent; clients are still served correctly, because
their metadata comes from the conditional download above, and package
files stay cached. The documentation says: a repository that protects
its indexes wants switch 2.

### What operators see

- Request line: whether the request was checked and the answer, with
  `upstream_status`. New outcomes for a refused client and for a check
  that could not be made.
- Counters for checks by result, and a duration histogram.
- Status: the configured rules (host, prefix, which switches, when the
  credentials file was last loaded). Never a credential.
- `docs/configuration.md`, `docs/log-fields.md`, the annotated default
  config, a README section with the ESM recipe, `Changelog.md` and the
  release notes.

## Phases

1. **The rule, the shared plumbing and switch 1.** Config and scope
   matching; a per-request header and the redirect rule in the fetch
   layer; the client check; the metadata and hot-prefetch rules; 401/403
   inside a scope; logs, counters, docs. Closes #37.
2. **Switch 2.** The file parser and reload, the fetch layer's lookup,
   status, docs.

Each phase is merged only when its own tests pass and the whole existing
suite still does. Which release carries them is the maintainer's
decision.

## Proof

Every behaviour above gets a test that fails without it. At least:

- no rule configured: the existing suites pass unchanged, and a hit makes
  no upstream request;
- the check's whole answer table, with and without a client header,
  including the HEAD fallback;
- a hit in a checked scope is refused for a client upstream refuses, and
  served for one it accepts;
- several clients with different credentials waiting on one download;
- the header is absent from every log line at debug level, from error
  strings and from the status output;
- the redirect rule: same host kept; subdomain, other host, other port
  and `http` dropped;
- 401/403 inside a scope deletes nothing and marks nothing absent; the
  same answers outside a scope behave as before;
- the credentials file: a verbatim Pro file, apt's matching order,
  reload, a broken re-read keeping the old credentials;
- end to end with real apt, through the MITM path, against a test
  upstream that protects `pool/` only and one that protects everything.
  This needs the apt tooling (`nix-shell -p dpkg apt`); a skipped run is
  not a pass.

A real Ubuntu Pro token cannot be part of the test suite. The last proof
is a release candidate tried by the maintainer or the issue's reporter
against `esm.ubuntu.com`.

**Done 2026-12-11 for switch 1.** The issue's reporter ran 1.1.0-rc6 with
`host = "esm.ubuntu.com"` and `client_auth = "upstream"` against
`esm.ubuntu.com` and reported no problems (issue #37). Switch 2 has not
been tried against `esm.ubuntu.com`: its proof is still the fixtures of
`e2e/auth`, which CI runs on three client images.

## Left to the builder

- Go names, where the header travels between handler and fetch layer,
  and the exact log field, outcome and metric names (following
  `docs/log-fields.md`).
- The check's deadline value and how the check shares the fetch client's
  transport.
- The status output's layout.
- How the credentials-file parser is split from the rule lookup.
- Whether a check's upstream bytes count in usage statistics, and under
  which purpose label.
- How `internal/freshness` learns whether a request is in scope
  (`classify` is a pure function of the status today, called from the
  probe, anchorless, first-adoption, maintenance and current-form code).
  A scope lookup among the Checker's and Adopter's dependencies is the
  expected shape. Whatever the seam, a request outside every scope must
  be classified exactly as before.
