# Authenticated Upstream Repositories Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Let apt clients use repositories that want credentials (Ubuntu Pro ESM first) through the cache, with two default-off switches per repository rule: a per-request client check against upstream, and the cache's own credentials file.

**Architecture:** A new `[[upstream_auth]]` config table becomes an `upstreamauth.Set` (rule lookup by canonical scheme, host and path prefix). The fetch layer learns to send an `Authorization` header under strict rules and to ask upstream one question without downloading (`Probe`). The handler checks each in-scope client request before any other work and passes the client's header only to that request's own download. `internal/freshness` treats 401/403 inside a scope as "needs credentials", never "absent". Phase 2 adds a credentials file in apt's `auth.conf` format, consulted by the fetch layer for every request the cache makes.

**Tech Stack:** Go (stdlib `net/http`, `httptest`), TOML config (`BurntSushi/toml`, as today), SQLite untouched, Docker for the real-apt end-to-end test.

**Spec:** `docs/superpowers/specs/2026-12-07-upstream-auth-design.md`. Read it first; this plan argues from it.

**Branch:** `feature/upstream-auth`, off `main` 2589441.

## Global Constraints

- With no `[[upstream_auth]]` table the daemon behaves exactly as before: no new upstream request, no changed status, no changed log line. Every existing test passes unchanged.
- A client's `Authorization` header is never written to disk, never put in a log line, an error string, a metric label or the status output, and never used for any request but that client's own check and download.
- A credential is sent only to an `https` URL whose host equals the target's canonical host, and never again in a fetch once any redirect left that scheme, host or port.
- No database schema change. Never edit a migration file.
- Inside a rule's scope the cache's own 401/403 deletes nothing, marks nothing absent and changes no suite form. Outside every scope 401/403 mean what they mean today.
- No new dependency (`go.mod` unchanged).
- Every behaviour gets a test that is seen to fail before the code exists.
- `gofmt` clean, `golangci-lint run ./...` clean. Keep and update `AIDEV-NOTE` anchors near code you change; add one where the code is security-relevant or surprising. Never remove an existing `AIDEV-` comment.
- Commit after each task. Commit messages end with `Co-Authored-By: Claude Fable 5.2 <noreply@anthropic.com>`.
- Real-apt tests need Docker; fixture tools (`dpkg-deb`, `apt-ftparchive`) run inside the container. A skipped test is not a pass: say so in the report.

## Review Focus

Inputs and conditions the spec implies, each pinned by a test in the task named:

1. A client header that is not Basic (`Bearer abc`), or has unusual spacing, reaches upstream byte for byte (Task 5).
2. A rule's `host` written with upper case, a trailing dot, a port or a scheme is normalised (case only) or refused with a message that names the key (Task 1).
3. A client that disconnects while its check is waiting or in flight releases its check slot and logs `client_canceled`; no goroutine is left (Task 5).
4. Upstream refuses the download after the check passed (a token revoked in between): the client gets that 401 with `WWW-Authenticate`, and nothing is cached (Task 6).
5. A credentials file replaced by rename, emptied half-way through a write, or written with CRLF, tabs and comments: the last good credentials stay in use until a good file appears (Task 11).

## File Structure

| File | Responsibility |
|---|---|
| `internal/config/config.go` (modify) | `UpstreamAuthRule`, `Config.UpstreamAuth`, defaults, validation |
| `internal/upstreamauth/rules.go` (create) | `Set`, `Rule`, scope matching, rejection notes, status |
| `internal/upstreamauth/authconf.go` (create, phase 2) | parser for apt's `auth.conf` format |
| `internal/upstreamauth/credentials.go` (create, phase 2) | file-backed credentials of one rule: load, pick, reload |
| `internal/fetch/auth.go` (create) | sending rule, redirect rule, `Authorizer`, `Probe` |
| `internal/fetch/fetch.go`, `conditional.go` (modify) | call the sending rule; `Target.Authorization`; `Options.Authorizer` |
| `internal/handler/client_auth.go` (create) | the client check, its responses, log attributes and metrics |
| `internal/handler/handler.go`, `revalidate_file.go`, `suite_rows.go` (modify) | call the check; pass the header to the request's own download; metadata rule; by-hash rule |
| `internal/freshness/probe.go` and its callers, `hot_prefetch.go` (modify) | "needs credentials"; hot-prefetch skip |
| `internal/admin/…` (modify) | rules in the status output |
| `cmd/apt-cacher-ultra/main.go` (modify) | build the `Set`, wire it everywhere |
| `e2e/auth/` (create) | real apt against protected fixture repositories |
| `docs/configuration.md`, `docs/log-fields.md`, `packaging/config/config.toml.default`, `README.md`, `Changelog.md` (modify) | documentation |

---

# Phase 1: the rule, the plumbing, the client check

### Task 1: Config table `[[upstream_auth]]`

**Files:**
- Modify: `internal/config/config.go` (struct near `TrustedSigner`, field in `Config`, defaults beside the other `Defaults` code, validation beside the `trusted_signer` loop at ~1296)
- Test: `internal/config/upstream_auth_test.go` (create)

**Interfaces:**
- Produces:
  ```go
  type UpstreamAuthRule struct {
      Host            string `toml:"host"`
      PathPrefix      string `toml:"path_prefix"`
      ClientAuth      string `toml:"client_auth"`
      CredentialsFile string `toml:"credentials_file"`
  }
  // in Config:
  UpstreamAuth []UpstreamAuthRule `toml:"upstream_auth"`
  ```
  After load: `Host` lower-cased; `PathPrefix` defaults to `"/"`; `ClientAuth` defaults to `"none"`.

- [ ] **Step 1: Write the failing tests** in `upstream_auth_test.go`, loading TOML through the package's existing load helper (see `phase6_7_config_test.go` for the pattern):

  | Test | Input | Expect |
  |---|---|---|
  | `TestUpstreamAuth_AbsentIsEmpty` | no table | `len(cfg.UpstreamAuth) == 0`, valid |
  | `TestUpstreamAuth_Defaults` | `host="ESM.Ubuntu.com"`, `client_auth="upstream"` | `Host=="esm.ubuntu.com"`, `PathPrefix=="/"` |
  | `TestUpstreamAuth_NeitherSwitch` | `host` only | error containing `upstream_auth[0]` and `client_auth` and `credentials_file` |
  | `TestUpstreamAuth_BadHost` | each of `""`, `"https://x.org"`, `"x.org:443"`, `"x.org/"`, `"x.org."`, `"x org"`, `"^x\\.org$"` | error containing `upstream_auth[0].host` |
  | `TestUpstreamAuth_BadPrefix` | each of `"apps/"`, `"/apps"`, `"/a//b/"`, `"/a/../b/"`, `"/a%2f/"` | error containing `upstream_auth[0].path_prefix` |
  | `TestUpstreamAuth_BadClientAuth` | `client_auth="yes"` | error containing `upstream_auth[0].client_auth` and `"none"` and `"upstream"` |
  | `TestUpstreamAuth_Duplicate` | two rules, same host and prefix | error containing `upstream_auth[1]` and `duplicate` |
  | `TestUpstreamAuth_SameHostTwoPrefixes` | `/apps/` and `/infra/` on one host | valid |

- [ ] **Step 2: Run** `go test ./internal/config/ -run TestUpstreamAuth -v`. Expected: FAIL (unknown field or undefined).
- [ ] **Step 3: Implement** the struct, the field, the defaults and the validation. A host is valid when, after lower-casing, it matches `^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`. `credentials_file` is only checked for non-emptiness here; reading it is Task 11. The allowlist check is in Task 5 (it needs the fetch client).
- [ ] **Step 4: Run** `go test ./internal/config/ -v`. Expected: PASS, including `default_config_file_test.go` (if that test demands every key appear in `packaging/config/config.toml.default`, add a commented-out example block there now, using the keys above).
- [ ] **Step 5: Commit** `feat(config): the [[upstream_auth]] table`.

### Task 2: `internal/upstreamauth`: rule set and scope lookup

**Files:**
- Create: `internal/upstreamauth/rules.go`
- Test: `internal/upstreamauth/rules_test.go`

**Interfaces:**
- Consumes: `config.UpstreamAuthRule` (Task 1).
- Produces:
  ```go
  package upstreamauth

  type Rule struct {
      Host       string
      PathPrefix string
      ClientAuth bool   // switch 1
      // unexported: credentialsFile string, rejection time, (phase 2) credentials
  }
  func (r *Rule) HasCredentials() bool   // credentials_file is set
  func (r *Rule) ClientOnly() bool       // ClientAuth && !HasCredentials()
  func (r *Rule) NoteRejected(at time.Time)
  func (r *Rule) Status() RuleStatus

  type RuleStatus struct {
      Host           string     `json:"host"`
      PathPrefix     string     `json:"path_prefix"`
      ClientAuth     bool       `json:"client_auth"`
      Credentials    bool       `json:"credentials"`
      LastRejectedAt *time.Time `json:"last_rejected_at,omitempty"`
      // phase 2 adds CredentialsLoadedAt *time.Time `json:"credentials_loaded_at,omitempty"`
  }

  type Set struct{ /* rules grouped by host, longest prefix first */ }
  func New(rules []config.UpstreamAuthRule) (*Set, error)
  func (s *Set) Match(scheme, host, path string) *Rule      // nil when out of scope
  func (s *Set) HostHasClientAuth(scheme, host string) bool
  func (s *Set) Status() []RuleStatus
  ```
  Every method works on a nil `*Set` and a nil `*Rule` (no rule, `false`, empty), so callers need no nil checks.

- [ ] **Step 1: Write the failing tests:**
  - `TestMatch_Scope`: rules `{esm.ubuntu.com, /apps/}` and `{esm.ubuntu.com, /}`. `Match("https","esm.ubuntu.com","/apps/ubuntu/pool/x.deb")` returns the `/apps/` rule; `…,"/infra/x"` the `/` rule; `Match("http","esm.ubuntu.com","/apps/x")` nil; `Match("https","evil-esm.ubuntu.com","/apps/x")` nil; `Match("https","esm.ubuntu.com.evil.org","/apps/x")` nil; `Match("https","ESM.ubuntu.com","/apps/x")` nil (callers pass canonical, lower-case hosts).
  - `TestMatch_SegmentBoundary`: rule `/apps/` does not match `/appsX/y` nor `/apps` (no trailing slash).
  - `TestNilSet`: `(*Set)(nil).Match(...) == nil`, `HostHasClientAuth == false`, `Status()` empty; `(*Rule)(nil).ClientOnly() == false`.
  - `TestHostHasClientAuth`: true only for `https` and a host with at least one `ClientAuth` rule.
  - `TestClientOnly`: the four combinations of the two switches.
  - `TestNoteRejected`: `Status().LastRejectedAt` is nil, then the noted time; safe under `-race` with concurrent calls.
- [ ] **Step 2: Run** `go test ./internal/upstreamauth/ -v`. Expected: FAIL (package missing).
- [ ] **Step 3: Implement.** `Match` is a map lookup by host, then a short slice scan; with no rules it returns at once.
- [ ] **Step 4: Run** `go test -race ./internal/upstreamauth/ -v`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(upstreamauth): rule set and scope lookup`.

### Task 3: Fetch layer: sending an `Authorization` header safely

**Files:**
- Create: `internal/fetch/auth.go`
- Modify: `internal/fetch/fetch.go` (`Target`, `doAttempt` at the request build ~598, `CheckRedirect` ~328), `internal/fetch/conditional.go` (request build ~43)
- Test: `internal/fetch/auth_test.go` (TLS upstreams via `httptest.NewTLSServer` and `SetRootCAsForTest`, as `dialer_tls_seam_test.go` does)

**Interfaces:**
- Produces:
  ```go
  // in Target: the header value to send with this fetch; "" sends none.
  Authorization string

  // auth.go
  func (c *Client) authorize(req *http.Request, target *Target)   // sets the header when allowed
  func sameOrigin(a, b *url.URL) bool                              // https both, equal host (case-blind), equal effective port
  ```
- Sending rule (`authorize`): set `Authorization` only when the value is non-empty, `req.URL.Scheme == "https"`, and `normalizeHost(req.URL.Hostname()) == normalizeHost(target.CanonicalHost)`. Otherwise send none.
- Redirect rule (in `CheckRedirect`, after the existing policy checks): if `req.URL` or any URL in `via[1:]` is not `sameOrigin` with `via[0].URL`, delete `Authorization` from `req.Header`.

- [ ] **Step 1: Write the failing tests** (each upstream records the `Authorization` values it received):
  - `TestFetch_SendsTargetAuthorization`: `Target.Authorization = "Basic dXNlcjpwYXNz"` to a TLS upstream whose host is the canonical host: upstream saw exactly that value. Same for `Conditional`.
  - `TestFetch_NoAuthorizationByDefault`: empty field: upstream saw no header (both calls).
  - `TestFetch_NoAuthorizationOverHTTP`: plain `httptest.NewServer`: no header.
  - `TestFetch_NoAuthorizationWhenHostDiffers`: `CanonicalHost` differs from the URL's host: no header.
  - `TestFetch_ResumeKeepsAuthorization`: upstream drops the connection mid-body once; the Range retry carries the header.
  - `TestFetch_RedirectRule`, table: same origin (kept); other path same origin (kept); subdomain (dropped); other host (dropped); same host other port (dropped); `https`→`http` same host with `AllowHTTPSToHTTPRedirect` (dropped); A→B→A (dropped at B and on the return to A).
  - `TestFetch_AuthorizationNotSentToUpstreamProxy`: with `Options.Proxy` set (the pattern of `upstream_proxy_test.go`), the proxy's `CONNECT` request carries no `Authorization` header; the tunnelled request does.
  - `TestFetch_AuthorizationNeverLogged`: a debug-level logger captured into a buffer across a success, a 401, a blocked redirect and a transport error; the buffer and every returned `err.Error()` do not contain `dXNlcjpwYXNz`.
- [ ] **Step 2: Run** `go test ./internal/fetch/ -run 'TestFetch_.*Authorization|TestFetch_RedirectRule|TestFetch_ResumeKeeps' -v`. Expected: FAIL.
- [ ] **Step 3: Implement** `auth.go`, call `c.authorize(req, target)` right after `User-Agent` is set in `doAttempt` and `Conditional`, and add the redirect rule. Add an `AIDEV-NOTE` on the redirect rule: Go's own rule keeps the header for subdomains, which is not strict enough here.
- [ ] **Step 4: Run** `go test -race ./internal/fetch/`. Expected: PASS (whole package).
- [ ] **Step 5: Commit** `feat(fetch): send an Authorization header only to the target's own https origin`.

### Task 4: Fetch layer: `Probe`

**Files:**
- Modify: `internal/fetch/auth.go`, `internal/fetch/fetch.go` (`Client` gains a second `*http.Client` sharing the transport, whose `CheckRedirect` returns `http.ErrUseLastResponse`)
- Test: `internal/fetch/probe_test.go`

**Interfaces:**
- Consumes: `authorize` (Task 3).
- Produces:
  ```go
  type ProbeResult struct {
      Status          int
      WWWAuthenticate []string // upstream's values, in order; nil when none
      RangeFallback   bool     // Status is the answer to the Range GET, not to a HEAD
  }
  // Probe asks upstream about target.URL without downloading it and without
  // following redirects: one HEAD, or, when HEAD answers 405 or 501, one GET
  // with "Range: bytes=0-0" whose body is not read. No retries. The caller's
  // ctx is the deadline.
  func (c *Client) Probe(ctx context.Context, target *Target) (*ProbeResult, error)
  ```
  Errors: `ErrHostNotAllowed` (allowlist, before any I/O), `ErrTargetDenied` (deny ranges at dial), `ErrProxyAuthRequired` (a 407 from `upstream.proxy`), the context's error, any transport error unchanged. Any upstream status, 2xx to 5xx, is a result, not an error. Upstream traffic is attributed with `WithPurpose(ctx, "client_auth_check")` when the caller set no purpose.

- [ ] **Step 1: Write the failing tests:**
  - `TestProbe_HEADStatus`: upstream answers HEAD with each of 200, 304, 302, 401 (+`WWW-Authenticate: Basic realm="APT mirror"`), 403, 404, 500: `Status` matches, `WWWAuthenticate` carries the 401's value, the method seen is HEAD, no body read.
  - `TestProbe_DoesNotFollowRedirects`: a 302 to a second server: the second server is never asked.
  - `TestProbe_FallsBackToRangeGET`: HEAD answers 405 (and, second case, 501); upstream then sees `GET` with `Range: bytes=0-0` and answers 206, `RangeFallback` is true (and 200 with a 10 MiB body that the probe must not read: the test's handler blocks after the first write and the probe still returns).
  - `TestProbe_SendsAuthorization`: `Target.Authorization` arrives on the HEAD and on the fallback GET; over plain http it does not.
  - `TestProbe_HostNotAllowed`: `errors.Is(err, ErrHostNotAllowed)`, upstream never asked.
  - `TestProbe_ContextDeadline`: a silent upstream and a 50 ms context: returns within 1 s with the context's error.
- [ ] **Step 2: Run** `go test ./internal/fetch/ -run TestProbe -v`. Expected: FAIL.
- [ ] **Step 3: Implement** `Probe`.
- [ ] **Step 4: Run** `go test -race ./internal/fetch/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(fetch): Probe asks upstream about a URL without downloading it`.

### Task 5: Handler: the client check

**Files:**
- Create: `internal/handler/client_auth.go`
- Modify: `internal/handler/handler.go` (`Config`, `Handler`, `New`, `ServeHTTP` after the flat-root note and before `newSuiteReq`), `internal/handler/suite_rows.go` (`suiteReq`), `internal/handler/metrics.go`, `cmd/apt-cacher-ultra/main.go` (build the set after `fetch.New` ~582, wire `handler.Config` ~1319)
- Test: `internal/handler/client_auth_test.go`, `cmd/apt-cacher-ultra/upstream_auth_wiring_test.go`

**Interfaces:**
- Consumes: `upstreamauth.Set.Match` (Task 2), `fetch.Client.Probe`, `fetch.ProbeResult` (Task 4).
- Produces:
  ```go
  // handler.go
  type Prober interface {
      Probe(ctx context.Context, target *fetch.Target) (*fetch.ProbeResult, error)
  }
  // in Config:
  UpstreamAuth *upstreamauth.Set
  Prober       Prober
  CheckLimiter *hostsem.Sem   // per-host limit of checks, separate from HostLimiter
  CheckTimeout time.Duration  // deadline of one check

  // suite_rows.go, in suiteReq:
  rule *upstreamauth.Rule // the request's rule; nil out of scope
  auth string             // the client's header for this request's own download:
                          // set only when rule.ClientOnly(); "" otherwise

  // client_auth.go
  func (h *Handler) checkClient(w http.ResponseWriter, r *http.Request, req *proxy.Request, start time.Time) (rule *upstreamauth.Rule, header string, proceed bool)
  ```
  `New` fails when the set has a `ClientAuth` rule and `Prober`, `CheckLimiter` or a positive `CheckTimeout` is missing.
- Behaviour of `checkClient`, in order:
  1. `rule := h.upstreamAuth.Match(req.CanonicalScheme, req.CanonicalHost, req.Path)` (the handler keeps `Config.UpstreamAuth` in a field named `upstreamAuth`). Nil, or `!rule.ClientAuth`: return `(rule, "", true)` with no other work.
  2. Header: more than one `Authorization` value, or one longer than 8192 bytes: answer 400, outcome `bad_request`, return not proceed.
  3. Acquire a check slot for the host (`CheckLimiter`), under the request's context; run `Probe` with `fetch.Target{CanonicalHost: req.CanonicalHost, URL: req.UpstreamURL, Authorization: header}` under `CheckTimeout`.
  4. Map the answer:

     | Probe result | Response | Outcome | `auth_check` |
     |---|---|---|---|
     | 2xx, 304, 3xx (and 416 when `RangeFallback` is set) | proceed | (the request's own) | `allowed` |
     | 401, 403 | same status, upstream's `WWW-Authenticate` values, `X-Upstream-Status` | `auth_denied` | `denied` |
     | other 4xx | same status, `X-Upstream-Status` | `upstream_status` | `denied` |
     | 5xx, transport error, deadline, `ErrProxyAuthRequired` | as `respondUpstreamUnreachable` answers (502, `Retry-After`), without the stale-serve attempt | `auth_check_failed` | `failed` |
     | `ErrTargetDenied` | 403 | `forbidden` | `failed` |
     | request context cancelled | none | `client_canceled` | `failed` |

  5. The `auth_check` value and the probe's status go on the request line (attribute `auth_check`; `upstream_status` when denied or failed), carried the way `anchorLogAttrs` carries its attributes. Counters: `acu_upstream_auth_check_total{result,host}` and `acu_upstream_auth_check_duration_seconds{result,host}`, `result` one of `allowed`, `denied`, `failed`.
  6. Return `(rule, header-if-rule.ClientOnly()-else-"", true)` on `allowed`.
- `main.go`: `auth, err := upstreamauth.New(cfg.UpstreamAuth)`; for each rule, `!fetchClient.HostAllowed(rule.Host)` is a startup error naming `upstream_auth[i].host` and `upstream.allowed_host_regex`; `CheckLimiter: hostsem.New(cfg.Upstream.MaxConcurrentPerHost)`; `CheckTimeout: min(cfg.Upstream.ConnectTimeout + cfg.Upstream.IdleReadTimeout, 30*time.Second)`; `Prober: fetchClient`.

- [ ] **Step 1: Write the failing tests.** Use a TLS test upstream that answers by the `Authorization` it receives and counts requests per method, and a handler built the way `newTestHandlerWithFetchOpts` builds one, plus a set with one rule `{host of the upstream, "/", ClientAuth}`:
  - `TestClientCheck_NoRuleNoProbe`: no set; a miss then a hit: upstream saw one GET and zero HEADs; a client `Authorization` header is not forwarded. (The zero-rule guarantee.)
  - `TestClientCheck_OutOfScopeNoProbe`: rule for `/private/`; a request under `/public/`: zero HEADs.
  - `TestClientCheck_AnswerTable`: one case per row of the table above, with and without a client header; asserts status, `WWW-Authenticate`, `X-Upstream-Status`, the logged `outcome` and `auth_check`, and that no GET followed a refusal.
  - `TestClientCheck_HitIsCheckedToo`: client A (accepted) causes the miss; client B (refused, 401) then asks for the same file: B gets 401 and upstream saw B's header on a HEAD; client A again: 200 with `X-Cache: HIT`, one more HEAD, no second GET.
  - `TestClientCheck_NotStale`: cached file, upstream now unreachable (server closed), `serve_stale_when_upstream_down` on: 502, not the cached bytes.
  - `TestClientCheck_HeaderByteForByte` (Review Focus 1): headers `Bearer abc.def`, `Basic  dXNlcjpwYXNz` (two spaces), `basic dXNlcjpwYXNz`: upstream's HEAD saw the identical bytes.
  - `TestClientCheck_BadHeaders`: two `Authorization` headers: 400; a 9000-byte value: 400; zero upstream requests.
  - `TestClientCheck_ClientLeaves` (Review Focus 3): the upstream holds the HEAD; the client's context is cancelled; within 1 s the handler returns, the log line says `client_canceled`, and a following request gets a check slot at once with `CheckLimiter` of size 1.
  - `TestClientCheck_OwnLimiter`: `HostLimiter` of size 1 held by a blocked download; a check for another file on the same host still completes.
  - `TestClientCheck_MirrorMode`: a `[[mirror]]` route whose upstream is the TLS test upstream, in scope: the request is checked and the client's header reaches upstream on the HEAD (this pins that the canonical host of a mirror request equals its upstream URL's host; if it does not, stop and report, do not loosen Task 3's sending rule).
  - `TestClientCheck_HEADRequest`: a client HEAD for an in-scope hit is checked and answered 200 without a body.
  - `TestClientCheck_NeverLogged`: debug logger; after allowed, denied and failed requests the log buffer does not contain the credential.
  - `TestNew_ClientAuthNeedsProber`: `New` with a `ClientAuth` rule and no `Prober`: error.
  - `cmd/…/upstream_auth_wiring_test.go`: `TestServe_UpstreamAuthHostNotAllowed`: a rule whose host the allowlist refuses: startup error naming both keys.
- [ ] **Step 2: Run** `go test ./internal/handler/ -run 'TestClientCheck|TestNew_ClientAuth' -v`. Expected: FAIL.
- [ ] **Step 3: Implement** `client_auth.go` and the call in `ServeHTTP`: `rule, hdr, ok := h.checkClient(w, r, req, start); if !ok { return }`, then after `sr := newSuiteReq(req)`: `sr.rule, sr.auth = rule, hdr`. Wire `main.go`. `AIDEV-NOTE` at the call: the check must stay before anchor revalidation, the flip barrier and the hit path.
- [ ] **Step 4: Run** `go test -race ./internal/handler/ ./cmd/apt-cacher-ultra/`. Expected: PASS (both packages whole).
- [ ] **Step 5: Commit** `feat(handler): check each client request of a client_auth scope with upstream`.

### Task 6: Handler: the request's own download, unadopted metadata, by-hash

**Files:**
- Modify: `internal/handler/handler.go` (`serveCacheMiss` ~1635, `runFetch` ~2087, `fetchSnapshotMember` ~1937 and its caller, `respondError` 4xx case ~2642, `tryByHashContentAddressed` ~984), `internal/handler/revalidate_file.go` (`copyToCheck`)
- Test: `internal/handler/client_auth_download_test.go`

**Interfaces:**
- Consumes: `suiteReq.rule`, `suiteReq.auth` (Task 5), `fetch.Target.Authorization` (Task 3).
- Produces:
  ```go
  func (h *Handler) runFetch(ctx context.Context, req *proxy.Request, file aptpath.SuiteFile, trackedAtStart bool, cached *cachedCopy, auth string) sfResult
  func (h *Handler) fetchSnapshotMember(ctx context.Context, req *proxy.Request, mem *cache.SnapshotMember, snapshotID int64, maxBytes int64, auth string) sfResult
  func (h *Handler) copyToCheck(req *proxy.Request, row *cache.URLPath, validated bool, sr *suiteReq) *cachedCopy
  // sfResult gains: wwwAuthenticate []string  (upstream's values on a 401/403 download)
  ```
- Rules:
  - `auth` goes into `fetch.Target.Authorization` of that download and nowhere else. The singleflight key is unchanged; the leader's header is the one sent.
  - `copyToCheck` also returns the cached copy when `sr.rule.ClientOnly() && req.IsMetadata` (reached only for a suite without an adopted snapshot: `tryURLPathHit` is the unadopted regime). The blob-missing and host-no-longer-allowed exits stay as they are.
  - A 401/403 from a download in a `ClientAuth` scope is answered with upstream's `WWW-Authenticate` (`fetch.StatusError` gains what it needs to carry the values; outside a scope the response is unchanged).
  - `tryByHashContentAddressed` returns "not served" when `h.upstreamAuth.HostHasClientAuth(req.CanonicalScheme, req.CanonicalHost)` and the request's rule is nil or has no `ClientAuth`.

- [ ] **Step 1: Write the failing tests** (upstream protects everything unless said otherwise; rule is client-only):
  - `TestClientAuth_MissUsesClientHeader`: an accepted client's miss: the GET carried that client's header; the file is cached.
  - `TestClientAuth_SnapshotMemberRecovery`: an adopted suite whose member blob is gone: the recovery GET carried the client's header.
  - `TestClientAuth_Coalesced`: clients A and B (different accepted credentials) ask together while the upstream holds the GET: two HEADs (one per client, each with its own header), one GET with A's or B's header, both get 200.
  - `TestClientAuth_RevokedBetween` (Review Focus 4): the HEAD is accepted, the GET answers 401 with `WWW-Authenticate`: the client gets 401 with that header; a later accepted request causes a fresh GET (nothing was cached).
  - `TestClientAuth_UnadoptedMetadataIsAskedEachTime`: `InRelease` and a `Packages.gz` of a suite with no snapshot: each request causes a conditional GET with the client's header; a 304 serves the cached copy (`X-Cache: HIT`), a changed body is served and stored; a client upstream refuses gets 401 from the check.
  - `TestClientAuth_AdoptedMetadataFromSnapshot`: with an adopted snapshot the same requests cause a HEAD and no GET.
  - `TestClientAuth_PackagesStayCached`: a `.deb` hit causes a HEAD and no GET.
  - `TestClientAuth_ByHashOutsideScope`: rules `{host, /private/, ClientAuth}`; a blob fetched under `/private/`; a by-hash request for its hash under a tracked suite in `/public/` is not served from the pool (it goes to the miss path).
  - `TestNoRule_CopyToCheckUnchanged`: without a set, metadata hits of an unadopted suite are served from the cache with no upstream request, as before.
- [ ] **Step 2: Run** `go test ./internal/handler/ -run 'TestClientAuth_|TestNoRule_' -v`. Expected: FAIL.
- [ ] **Step 3: Implement.** Update the `AIDEV-NOTE` in `revalidate_file.go` to name the second kind of file the path now serves.
- [ ] **Step 4: Run** `go test -race ./internal/handler/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(handler): the client's header on its own download; unadopted metadata asked each time`.

### Task 7: Freshness: "needs credentials", and no warming without credentials

**Files:**
- Modify: `internal/freshness/probe.go` (`classify`, `probeOutcome`), its callers (`check.go:666,898,965`, `current_form.go:481`, `probe.go:129`), `anchorless.go:284`, `first_adoption.go:203`, `maintenance_check.go:105,112`, `freshness.go` (`Config`), `adoption.go` (`AdoptionConfig`), `hot_prefetch.go` (~300), `cmd/apt-cacher-ultra/main.go` (`checkerConfig` ~1271, adopter ~1140)
- Test: `internal/freshness/upstream_auth_test.go`

**Interfaces:**
- Consumes: `upstreamauth.Set.Match`, `Rule.NoteRejected`, `Rule.ClientOnly`, `Rule.HasCredentials` (Task 2).
- Produces:
  ```go
  // freshness.go Config and adoption.go AdoptionConfig both gain:
  UpstreamAuth *upstreamauth.Set

  var ErrNeedsCredentials = errors.New("freshness: upstream wants credentials for this repository")

  // probe.go
  func classify(res *fetch.ConditionalResult, err error, sniff func([]byte) bool, conditional bool, rule *upstreamauth.Rule) probeOutcome
  // probeOutcome gains: needsCredentials bool
  ```
- Rules:
  - `classify` with a non-nil `rule` and a 401/403: `class: classUnknown`, `status` kept, `needsCredentials: true`, `err` wrapping `ErrNeedsCredentials`. With a nil rule: exactly as today.
  - `authDenied()` reports false when `needsCredentials` is set, so the anchorless delete (anchorless.go:284) and `signatureDenied` do not fire. The two `maintenance_check.go` conditions keep their result (unknown already satisfies them).
  - Every caller passes the rule of the URL it asked for: `c.upstreamAuth.Match(scheme, host, path of the URL)` (the Checker and the Adopter keep the set in a field named `upstreamAuth`).
  - On a `needsCredentials` outcome: `rule.NoteRejected(now)`, counter `acu_upstream_auth_rejected_total{host}`, and one WARN a minute per rule (`observability.LogLimiter`) named `upstream_auth_needs_credentials` with `canonical_host`, `path_prefix`, `suite_path`, `upstream_status`, `have_credentials` (bool).
  - Hot prefetch: when the rule of the package's URL is `ClientOnly()`, the package is not requested and not counted as a failure.

- [ ] **Step 1: Write the failing tests:**
  - `TestClassify_NeedsCredentials`: 401 and 403 with a rule: unknown, `needsCredentials`, `errors.Is(o.err, ErrNeedsCredentials)`, `authDenied() == false`; with nil rule: `classAbsent`, `authDenied() == true` (today's result); 404 with a rule: `classAbsent` (the accepted limit).
  - `TestCheck_NeedsCredentials_AdoptedSuite`: an adopted suite in scope whose `InRelease` now answers 401: the check ends failed (streak +1), the snapshot pointer is unchanged, no `anchor_absent` record, the rule's `LastRejectedAt` is set, the WARN is logged once for two checks inside a minute.
  - `TestCheck_NeedsCredentials_OutOfScopeUnchanged`: the same upstream and no rule: the result is what `main` produces today (`anchor_absent`); assert the exact result string the existing tests assert.
  - `TestAnchorless_NeedsCredentials_NoDelete`: a flat suite in scope with a cached `InRelease`, whose anchor answers 401 while an index answers 200: the cached anchor row still exists afterwards. Without the rule the row is deleted (today's behaviour, ruling PG-28).
  - `TestFirstAdoption_NeedsCredentials`: a suite with no snapshot whose probes all answer 401, in scope: the check fails, nothing is recorded as unsigned or absent.
  - `TestHotPrefetch_SkipsClientOnlyScope`: an adoption with a hot package in a client-only scope: upstream sees no request for the `.deb`, no failure is logged or counted; with a rule that has `credentials_file` set, the request is made.
- [ ] **Step 2: Run** `go test ./internal/freshness/ -run 'NeedsCredentials|TestHotPrefetch_SkipsClientOnly' -v`. Expected: FAIL.
- [ ] **Step 3: Implement.** Update the `AIDEV-NOTE` above `classify` ("the one place a status becomes a class") with the scope rule.
- [ ] **Step 4: Run** `go test -race -timeout 10m ./internal/freshness/` and `go test ./cmd/apt-cacher-ultra/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(freshness): 401/403 inside an upstream_auth scope means needs credentials`.

### Task 8: Status, documentation, and the daemon-level proof

**Files:**
- Modify: the admin status code that builds the JSON status (find the struct that carries `tls_mitm`; `cmd/apt-cacher-ultra/status_tls_mitm_integration_test.go` shows the path), `cmd/apt-cacher-ultra/main.go` (pass the set to admin), `docs/configuration.md` (new section after `[tls_mitm]`), `docs/log-fields.md`, `packaging/config/config.toml.default`, `README.md`, `Changelog.md`
- Test: `cmd/apt-cacher-ultra/upstream_auth_integration_test.go`, the admin package's status test

**Interfaces:**
- Consumes: `upstreamauth.Set.Status()` (Task 2), everything above.
- Produces: status JSON key `upstream_auth`: the array of `RuleStatus`; omitted when there is no rule.

- [ ] **Step 1: Write the failing tests:**
  - Admin: `TestStatus_UpstreamAuth`: with one rule the status JSON has `upstream_auth[0]` equal to `{"host":…,"path_prefix":"/","client_auth":true,"credentials":false}`; with no rule the key is absent; the JSON never contains a credential.
  - `TestServe_MITM_ClientAuthCheck` (the whole daemon, modelled on `mitm_metrics_integration_test.go`): a TLS upstream that serves `dists/` to anyone and wants Basic credentials for `pool/`; config with MITM on and `[[upstream_auth]] host=<upstream>, client_auth="upstream"`. Through `CONNECT`: (a) `InRelease` without credentials: 200; (b) a `.deb` with good credentials: 200, and again: 200 with `X-Cache: HIT` and no second upstream GET; (c) the `.deb` without credentials: 401 with `WWW-Authenticate: Basic realm="APT mirror"`; (d) with wrong credentials: 401; (e) the metrics endpoint shows `acu_upstream_auth_check_total` for `allowed` and `denied`.
- [ ] **Step 2: Run** both tests. Expected: FAIL.
- [ ] **Step 3: Implement** the status field and write the documentation:
  - `docs/configuration.md`: the table's keys, the scope rule, what switch 1 does and costs (one upstream request per request in scope; no serving while upstream is unreachable; hot prefetch off in a client-only scope), the Ubuntu Pro recipe (`host = "esm.ubuntu.com"`, `client_auth = "upstream"`, clients use the MITM proxy and trust its CA), and that a repository protecting its indexes wants `credentials_file`.
  - `docs/log-fields.md`: `auth_check`, outcomes `auth_denied` and `auth_check_failed`, the WARN `upstream_auth_needs_credentials`, the three metrics.
  - `packaging/config/config.toml.default`: a commented-out example.
  - `README.md`: a short "Repositories that want credentials (Ubuntu Pro ESM)" section linking to the configuration page.
  - `Changelog.md`: an entry under the unreleased heading, crediting issue #37.
- [ ] **Step 4: Run** `go test ./...` and `golangci-lint run ./...`. Expected: PASS, clean.
- [ ] **Step 5: Commit** `feat: upstream_auth in the status output; documentation`.

### Task 9: Real apt, end to end

**Files:**
- Create: `e2e/auth/Dockerfile`, `e2e/auth/run.sh`, `e2e/auth/test.sh`, `e2e/auth/build-fixtures.sh`, `e2e/auth/nginx.conf`, `e2e/auth/README.md` (model: `e2e/flat/`, one container per client image holding nginx, the daemon and apt)
- Modify: `Makefile` (target `e2e-auth`, add the scripts to `SHELL_SCRIPTS`)

**Interfaces:**
- Produces: `make e2e-auth` (`E2E_AUTH_IMAGES`, default `ubuntu:24.04 debian:12 ubuntu:22.04`; `E2E_AUTH_NAME`, default `acu-e2e-auth`). Exit 0 only when every scenario on every image passed.
- Fixtures: two signed `dists/` repositories with one small package each, served by nginx over TLS with a test CA the cache and the direct-apt control trust: `pool-only.test` (Basic credentials for `/pool/` only, realm `APT mirror`, mirroring ESM) and `all.test` (credentials for everything). nginx logs `$http_authorization` so the scripts can compare what arrived. Names resolve through `/etc/hosts` in the container; `upstream.deny_target_ranges` in the test config is set so the loopback upstream is reachable.

- [ ] **Step 1: Write `test.sh` scenarios** (each prints `PASS <name>` or `FAIL <name>: reason`; phase 2 adds two more in Task 13):
  1. `pool-only-authorized`: apt with `auth.conf` (`machine pool-only.test login bearer password s3cret`) through the MITM proxy: `apt-get update` and `apt-get install` succeed; the daemon's request log shows `auth_check=allowed` for the `.deb`.
  2. `pool-only-cached`: a second authorized client (fresh apt lists and archives): install succeeds, the `.deb` line says `outcome=hit`, and nginx's log has exactly one GET for the `.deb`.
  3. `pool-only-no-credentials`: no `auth.conf`: `apt-get update` succeeds, `apt-get install` fails and apt's output contains `401`.
  4. `pool-only-wrong-credentials`: wrong password: install fails with `401`.
  5. `all-authorized`: `all.test`, client check only: update and install succeed twice; the second run's `InRelease` line shows `upstream_status=304`.
  6. `all-no-credentials`: `apt-get update` fails with `401`.
  7. `secret-not-logged`: `grep -c s3cret` over the daemon's whole log and its status output is 0, and so is the base64 of `bearer:s3cret`.
- [ ] **Step 2: Run** `E2E_AUTH_IMAGES=ubuntu:24.04 make e2e-auth` before writing the harness body. Expected: FAIL (no harness).
- [ ] **Step 3: Implement** the harness.
- [ ] **Step 4: Run** `make e2e-auth` (all default images) and `make shellcheck`. Expected: every scenario `PASS` on every image; shellcheck clean. Paste the summary lines into the task report.
- [ ] **Step 5: Commit** `test(e2e): real apt against repositories that want credentials`.

---

# Phase 2: the cache's own credentials

### Task 10: Parser for apt's `auth.conf`

**Files:**
- Create: `internal/upstreamauth/authconf.go`
- Test: `internal/upstreamauth/authconf_test.go`

**Interfaces:**
- Produces:
  ```go
  type Entry struct {
      Protocol string // "" when the machine token names none, else e.g. "https"
      Host     string // lower-case
      Port     string // "" when none
      Path     string // "" or a path starting with "/"; matched as a prefix, as apt does
      Login    string
      Password string
  }
  func ParseAuthConf(data []byte) ([]Entry, error)
  ```
  The grammar is apt's (`apt_auth.conf(5)`, `apt-pkg/contrib/netrc.cc`): whitespace-separated tokens `machine <[protocol://]host[:port][/path]>`, `login <x>`, `password <x>`, in any line layout; `#` starts a comment to the end of the line only where apt treats it so. Read the man page and `netrc.cc` before writing the tests, and record in a comment at the top of the file which apt version's source was read. An entry without a password, an unknown token, or a `machine` without a host is an error naming the line.

- [ ] **Step 1: Write the failing tests:**
  - `TestParseAuthConf_ProClientFile`: the exact bytes Ubuntu Pro Client writes, two lines:
    `machine esm.ubuntu.com/apps/ubuntu/ login bearer password AbC123  # ubuntu-pro-client` and the same for `/infra/ubuntu/` with `XyZ789`: two entries, `Host=="esm.ubuntu.com"`, `Path=="/apps/ubuntu/"`, `Login=="bearer"`, `Password=="AbC123"`.
  - `TestParseAuthConf_Layouts`: tokens split over lines; tabs; CRLF line ends; a blank line; a full-line comment: same entries.
  - `TestParseAuthConf_ProtocolAndPort`: `machine https://example.org:8443/repo login u password p` gives `Protocol=="https"`, `Port=="8443"`, `Path=="/repo"`; `machine http://example.org …` gives `Protocol=="http"`.
  - `TestParseAuthConf_Errors`: `machine x.org login u` (no password); `machine`; `frobnicate x`: errors naming the line.
  - `TestParseAuthConf_Empty`: empty input: no entries, no error.
- [ ] **Step 2: Run** `go test ./internal/upstreamauth/ -run TestParseAuthConf -v`. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test ./internal/upstreamauth/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(upstreamauth): parse apt's auth.conf format`.

### Task 11: A rule's credentials: load, pick, reload

**Files:**
- Create: `internal/upstreamauth/credentials.go`
- Modify: `internal/upstreamauth/rules.go` (`New` loads each rule's file; `RuleStatus.CredentialsLoadedAt`)
- Test: `internal/upstreamauth/credentials_test.go`

**Interfaces:**
- Consumes: `ParseAuthConf`, `Entry` (Task 10).
- Produces:
  ```go
  // Authorization returns the header value apt would send for u under this
  // rule's credentials file ("Basic " + base64(login + ":" + password)), or ""
  // when the rule has no file or no entry matches u.
  func (r *Rule) Authorization(u *url.URL) string

  // Set implements fetch.Authorizer (Task 12):
  func (s *Set) Authorization(canonicalHost string, u *url.URL) string
  ```
- Rules:
  - `New` reads every `credentials_file`. Unreadable, unparsable, or no usable entry for the rule's host: an error naming `upstream_auth[i].credentials_file` and the path, never the file's contents.
  - Usable entries: `Host` equals the rule's host and `Protocol` is `""` or `"https"`. Others are ignored.
  - Picking, for `u`: the first usable entry, in file order, whose `Port` is empty or equals `u`'s port and whose `Path` is empty or a prefix of `u.Path` (apt's rule). The rule's own `path_prefix` already limited which requests ask.
  - `Set.Authorization`: `""` unless `u.Scheme == "https"`; then `s.Match("https", canonicalHost, u.Path)` and that rule's `Authorization(u)`.
  - Reload: before answering, at most once a second, `stat` the file; a changed size or modification time re-reads it (the convention of `internal/admin/auth.go`). A failed re-read keeps the last good entries and logs WARN `upstream_auth_credentials_reload_failed` with `path` and `err` (no contents); a good re-read logs INFO `upstream_auth_credentials_reloaded`. `CredentialsLoadedAt` is the last good load. `New` takes the logger and a clock through an options struct so tests control time:
    ```go
    type Options struct { Logger *slog.Logger; Now func() time.Time }
    func NewWithOptions(rules []config.UpstreamAuthRule, o Options) (*Set, error)   // New calls it with defaults
    ```

- [ ] **Step 1: Write the failing tests:**
  - `TestCredentials_ProFile`: the Pro file from Task 10, rule `{esm.ubuntu.com, /}`: `Authorization` for `https://esm.ubuntu.com/apps/ubuntu/pool/x.deb` is `"Basic " + base64("bearer:AbC123")`; for `/infra/ubuntu/…` the other token; for `/fips/…` `""`.
  - `TestCredentials_FileOrderWins`: two entries that both match: the first is used.
  - `TestCredentials_IgnoresOtherHostsAndHTTP`: entries for another host and an `http://` entry for the rule's host are never returned; a file holding only those fails `New`.
  - `TestCredentials_StartErrors`: missing file, unparsable file: error contains `upstream_auth[0].credentials_file` and the path and not the password.
  - `TestCredentials_Reload`: rewrite the file with a new password and advance the clock 2 s: the new value is returned and `CredentialsLoadedAt` moved.
  - `TestCredentials_BadReloadKeepsLastGood` (Review Focus 5): in turn, truncate the file to zero bytes, write half an entry, delete it, replace it by rename with a good file: the old value is returned through the three bad states (one WARN each time the file changed, none repeated while it stays the same), then the new one. Variants of the good file with CRLF, tabs and comments load.
  - `TestSetAuthorization`: `http` URL: `""`; out-of-scope path: `""`; nil set: `""`. Safe under `-race` with concurrent callers during a reload.
- [ ] **Step 2: Run** `go test ./internal/upstreamauth/ -run 'TestCredentials|TestSetAuthorization' -v`. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test -race ./internal/upstreamauth/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(upstreamauth): a rule's credentials file, reloaded when it changes`.

### Task 12: The cache's credentials on every request it makes

**Files:**
- Modify: `internal/fetch/auth.go` (`Authorizer`, `authorize`), `internal/fetch/fetch.go` (`Options.Authorizer`, `Client`), `cmd/apt-cacher-ultra/main.go` (build the set before `fetch.New`; pass it as `Authorizer`; the startup log line lists the rules without credentials), `internal/freshness` (the WARN's `have_credentials`), admin status (`credentials_loaded_at`)
- Test: `internal/fetch/authorizer_test.go`, `internal/handler/client_auth_both_test.go`, `internal/freshness/upstream_auth_test.go` (extend), `cmd/apt-cacher-ultra/upstream_auth_integration_test.go` (extend)

**Interfaces:**
- Consumes: `Set.Authorization` (Task 11), `suiteReq.auth` being empty when the rule has credentials (Task 5).
- Produces:
  ```go
  // fetch
  type Authorizer interface {
      Authorization(canonicalHost string, u *url.URL) string
  }
  // in Options:
  Authorizer Authorizer
  ```
  `authorize` picks the value: `target.Authorization` when set, else `c.authorizer.Authorization(target.CanonicalHost, req.URL)` when an authorizer is set; then applies Task 3's sending rule unchanged. It runs for `Fetch`, `Conditional` and `Probe` alike, so adoption, freshness, hot prefetch and recovery need no change of their own.
  The handler's check always sends the client's header (it sets `Target.Authorization` to it; an empty client header on a rule with credentials must still be checked without the cache's credentials: `Target` gains `NoAuthorizer bool`, set by `checkClient`).

- [ ] **Step 1: Write the failing tests:**
  - `TestAuthorizer_AllCalls`: with an authorizer returning a value for the upstream's host: `Fetch`, `Conditional` and `Probe` each send it; over http none does; `Target.Authorization` wins when set; `NoAuthorizer` suppresses it; the redirect rule of Task 3 applies to it (table rerun with the authorizer as the source).
  - `TestCredentialsOnly_ServesEveryone` (handler): rule with a credentials file and no client check: a client without any header gets a protected `.deb` (the GET carried the cache's credentials), then a hit with no upstream request at all.
  - `TestBothSwitches`: the check's HEAD carries the client's header, never the cache's; the download's GET carries the cache's, never the client's; a client upstream refuses gets 401 though the file is cached; a client without a header is checked with no header.
  - `TestFreshness_UsesCredentials`: an upstream protecting everything, rule with credentials: a suite's check and adoption succeed (every request carried the cache's credentials) and hot prefetch requests the package.
  - `TestFreshness_CredentialsRefused`: the same with a wrong password: `needsCredentials`, and the WARN has `have_credentials=true`.
  - `TestServe_MITM_CredentialsOnly` (whole daemon): a client without credentials installs through MITM; the status JSON shows `credentials: true` and `credentials_loaded_at`, and contains no credential.
- [ ] **Step 2: Run** the new tests. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test -race -timeout 10m ./...`. Expected: PASS.
- [ ] **Step 5: Commit** `feat: the cache's own credentials on every upstream request in scope`.

### Task 13: Documentation and real apt for phase 2

**Files:**
- Modify: `docs/configuration.md`, `docs/log-fields.md`, `packaging/config/config.toml.default`, `README.md`, `Changelog.md`, `e2e/auth/test.sh`, `e2e/auth/README.md`

- [ ] **Step 1: Add the scenarios to `e2e/auth/test.sh`:**
  8. `credentials-only`: `all.test`, rule with `credentials_file` (the same `machine all.test login bearer password s3cret` line apt would use) and no client check; a client **without** `auth.conf` updates and installs.
  9. `apt-parity`: the `Authorization` value nginx logged for the daemon's requests in scenario 8 is byte-identical to the one it logged for a direct apt run (no proxy) using the same `auth.conf` line. Run it again with a password containing `%`, `:` and `+` characters.
  10. `both-switches`: client check plus credentials on `all.test`: an authorized client installs; a client without credentials gets `401` on `apt-get update`.
  11. `credentials-reload`: replace the credentials file with a wrong password: within 5 s a new install fails; restore it: it succeeds again, with no daemon restart.
- [ ] **Step 2: Run** `E2E_AUTH_IMAGES=ubuntu:24.04 make e2e-auth`. Expected: scenarios 8 to 11 FAIL (not implemented in the harness config yet) or PASS only after the harness passes the new config; fix the harness, not the daemon, unless a scenario shows a daemon fault. A daemon fault found here goes back to its task with a failing Go test first.
- [ ] **Step 3: Write the documentation:** `credentials_file` (format, which entry is picked, reload, start-up errors, file permissions are the operator's), that this switch alone serves every client that can reach the cache and that for Ubuntu Pro the operator is responsible for the subscription's terms (one plain paragraph, no enforcement), the two new log events, the status fields, and a table of the three combinations of the switches.
- [ ] **Step 4: Run** `make e2e-auth` (all default images), `make shellcheck`, `go test ./internal/config/` (the default-config test). Expected: all `PASS`, clean.
- [ ] **Step 5: Commit** `docs: credentials_file; test(e2e): the cache's own credentials with real apt`.

### Task 14: Whole-branch proof

**Files:** none new.

- [ ] **Step 1: Run** `go build ./... && go vet ./...`. Expected: clean.
- [ ] **Step 2: Run** `make test-race` (`go test -race -timeout 10m ./...`). Expected: PASS. Report any skipped test by name.
- [ ] **Step 3: Run** `make lint` and `make check-deps`. Expected: clean; `git diff main -- go.mod go.sum` is empty.
- [ ] **Step 4: Zero-rule check.** Run the existing end-to-end lanes that need no network against the branch: `make e2e` and `E2E_FLAT_IMAGES=ubuntu:24.04 E2E_FLAT_UNSIGNED_IMAGES= make e2e-flat`. Expected: PASS, as on `main`.
- [ ] **Step 5: Secret sweep.** `git grep -n -i 'authorization' -- 'internal/**/*.go' ':!*_test.go'` and read every hit that logs, formats an error or builds a status value: none may include a header value or a password. Record the result in the report.
- [ ] **Step 6: Commit** anything the checks changed, as `chore: …`; otherwise nothing.
