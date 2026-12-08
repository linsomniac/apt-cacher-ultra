# Log field reference

Closed-value sets and presence semantics for the structured fields the
daemon emits on each per-request `request` log line, and for the
operational events listed under [Operational events](#operational-events).
Use this as the schema reference when building dashboards, alerts, or
log-ingest pipelines.

Source of truth: `internal/handler/handler.go` (`logRequestWithValidation`).
This file documents the locked surface — adding values requires a spec
amendment.

## Field-presence-as-signal pattern

Some fields are emitted **only when meaningful**. Absence is a signal,
not an error. This keeps log lines compact and lets operators grep
positively for the case they care about rather than filtering out
zero/false noise.

Fields that follow this pattern:

- `validated_hash` — emitted as `true` only when the served bytes
  matched a `package_hash` row. Never logged as `false`.
- `package_name` — emitted only when non-empty.
- `architecture` — emitted only when non-empty.
- `mitm` — emitted as `true` only when the request flowed through a
  CONNECT/MITM tunnel (SPEC6 §6.2.1).
- `upstream_status` — emitted only when a fetch was attempted; value 0
  means "fetch attempted, no response arrived" (timeout, dial denied).
  Value 204 means upstream answered 204 No Content: for an index or
  metadata path the empty file is served as a 200 and cached; for a
  suite's `InRelease`, `Release` or `Release.gpg`, a `.deb` or any other
  path the miss is refused (502 with `Retry-After`, outcome
  `bad_gateway`, nothing cached). Either way the fetch counts in
  `acu_fetch_total{outcome="no_content"}`, not `success` (see
  configuration.md, `[upstream]`).
  Value 304 on a line with `outcome=hit` (after 1.1.0-rc4): the cached
  copy of a file that is neither an index nor a package was checked with
  upstream, which answered that it is current, and the copy was served
  (`hit_coalesced` for a request that shared another request's check).
  When that check finds a changed file the line is an ordinary `miss`
  with `upstream_status=200`; when upstream cannot be reached it is
  `hit_stale`. A hit of a package, an index or a snapshot member carries
  no `upstream_status`. The check counts in
  `acu_fetch_total{outcome="cond_unchanged"}`, as a suite's unchanged
  freshness probe does (see configuration.md, *Files that are neither an
  index nor a package*).
- `snapshot_displaced` — emitted as `true` only when a by-hash request
  was served from one of its suite's displaced snapshots (spec C8
  retained by-hash, for a client holding an earlier `InRelease`);
  `X-Cache-Snapshot` names that snapshot.
- `flip_held_ms` — emitted only when an `InRelease`/`Release` request
  waited in a flip hold (spec C8): how long it waited, in milliseconds
  (about 20000 at most: the hold's 20 s bound, whose timer can fire a few
  milliseconds late; part of `duration_ms`). A request waits when it
  arrives, or right after it created its suite's row or found it created
  by another request after it arrived. Also on the `client_canceled` line
  of a held request whose client left while it waited.
- `auth_check` — emitted only on a request the cache checked with upstream
  for its client (an `[[upstream_auth]]` rule with `client_auth =
  "upstream"`; see [Repositories that want credentials](#repositories-that-want-credentials-upstream_auth)):
  `allowed`, `denied` (upstream answered `4xx`) or `failed` (the check could
  not be made, or upstream answered `5xx`). Absent on every other request.
- `auth_check_slot_timeout` — `true` on an `auth_check_failed` line whose
  check ran out of its time (the connect timeout plus the idle read timeout,
  at most 30 s) while it waited for a check slot for the host, before any
  upstream request: the host's other checks held every slot. Absent
  otherwise.

- `snapshot_id`, `checked_ago_s`, `behind_s`, `reval`, `reval_check`,
  `reval_wait_ms` — on requests for a suite's `InRelease` or `Release`
  only; see [Anchor requests](#anchor-requests).

Always-present fields (`method`, `url`, `canonical_host`, `path`,
`outcome`, `status`, `bytes_sent`, `duration_ms`, `client_addr`) are
documented in SPEC §10.

A request's query string is dropped before the cache key and the upstream
URL are built (issue #19): `url` shows the query as the client sent it,
and `path` is the path that was served. Requests that differ only in
their query share one cache entry.

## Anchor requests

A request for a suite's `InRelease` or `Release` — the file `apt update`
fetches first, and the one that decides which release the client sees —
records what it was served and what the cache knew at that moment. With
these fields, "the update was upstream but the cache did not have it" can
be answered from the request log: find the client's `InRelease` line.

| Field | Present | Meaning |
| --- | --- | --- |
| `snapshot_id` | The anchor was served from an adopted snapshot. | That snapshot (also the response's `X-Cache-Snapshot`). Match it with `adoption_finished`'s `resulting_snapshot_id` to see when that release was published. |
| `checked_ago_s` | The anchor was served from an adopted snapshot, and the suite has had a successful upstream check. | Seconds since the suite's last successful check, at the time of the response: how old the cache's knowledge of upstream was. After a request-time check it is about 0. |
| `behind_s` | The anchor was served from an adopted snapshot, and the cache knew of upstream content newer than it. | Seconds since it first saw that content: an adoption was running, waiting for a slot, or failing. Absent means the cache knew of nothing newer — not that upstream had nothing newer (`checked_ago_s` bounds that). |
| `reval` | A request-time check ran for this request (`freshness.revalidate_wait`) and was not simply turned away by the cooldown. | What the wait achieved, below. |
| `reval_check` | With `reval`. | The `freshness_check` result behind it (`not_modified`, `changed`, `changed_queued`, `failed`, …), or `busy` when the suite was busy with something the request could not wait for; empty when the check had not ended. |
| `reval_wait_ms` | With `reval`. | How long the request waited before it was served; part of `duration_ms`. |

`reval` is a closed set:

| Value | Meaning | The response is |
| --- | --- | --- |
| `current` | Upstream was asked — by this request's check, or by one already running that it waited for — and has nothing newer. | The current snapshot, confirmed. |
| `published` | Upstream had a new release and it was adopted while the request waited. | The new release. |
| `pending` | The cache knows of newer upstream content that was not published within the wait: its adoption is still running, waits for a slot, failed, or is held back by a failure record. | The previous release. `behind_s` says for how long it has been known. |
| `unknown` | Upstream could not be asked within the wait: the check failed, or had not finished. | The current snapshot, not confirmed. |
| `other` | The check ended in a state none of these describes (a refusal, an absent anchor); `reval_check` names it. | The current snapshot. |

A request the cooldown turned away (the suite was checked less than
`freshness.cooldown` ago) has no `reval`: nothing was asked, and
`checked_ago_s` says how recent the last answer is. An anchor that is not
served from a snapshot — a suite not adopted yet, or adoption disabled —
has `reval` fields only. A request whose client
left during the wait is logged `client_canceled`, like one that left
during a flip hold.

**Security note**: the `url` field is sanitized through `urlForLog`
before emission — proxy-form requests' userinfo (any
`http://user:pass@host/...` syntax) is stripped, so a malformed or
malicious proxy request cannot smuggle credentials into the log
stream.

## Client and peer addresses

`request` and `mitm_connect` retain the socket `IP:port` in `client_addr` by
default. With [cache.trusted_proxies](configuration.md#logging-client-addresses-behind-a-proxy)
configured, an accepted `X-Forwarded-For` chain supplies `client_addr` as a
canonical IP without a port. In that case `peer_addr` is also emitted with
the original socket address, including its port. IPv4-mapped forwarded
addresses are rendered as IPv4. No client port is invented from the proxy's
connection port.

Untrusted peers, missing headers, malformed trusted chains, and chains whose
trusted suffix exceeds the parsing limits use the original `client_addr`
with no `peer_addr`. Ignored prefixes do not count toward those limits, so
clients cannot suppress attribution by prepending junk. Each keep-alive
request is resolved independently. CONNECT and its inner request use the
same established identity; inner forwarding headers are ignored. This is a
logging setting only, with no effect on admin authentication or upstream
access policy. The startup event includes `cache_trusted_proxies`.

## `path_class` (SPEC6_5 §2.3)

Closed enum, 8 values. Emitted on every `request` log line where
`path != ""` (i.e. once URL parsing has succeeded). Drives the
`acu_serve_hash_validated_total{path_class=...}` Prometheus label
(SPEC6_5 §10.3).

| Value | Match rule | Example path |
|---|---|---|
| `binary_deb` | suffix `.deb` | `/ubuntu/pool/main/b/bash/bash_5.1_amd64.deb` |
| `binary_udeb` | suffix `.udeb` | `/debian/pool/main/d/d-i/foo_1.0_amd64.udeb` |
| `source_dsc` | suffix `.dsc` | `/debian/pool/main/b/bash/bash_5.1-2.dsc` |
| `source_tarball` | suffix `.tar.gz` / `.tar.xz` / `.tar.bz2` / `.diff.gz` | `/debian/pool/main/b/bash/bash_5.1.orig.tar.xz` |
| `pdiff_index` | suffix `/Packages.diff/Index` or `/Sources.diff/Index` | `/debian/dists/bookworm/main/binary-amd64/Packages.diff/Index` |
| `pdiff_patch` | regex below | `/debian/dists/bookworm/main/binary-amd64/Packages.diff/2026-05-09-1234.56.gz` |
| `metadata` | regex below | `/debian/dists/bookworm/InRelease` |
| `other` | nothing above matched | (e.g. an unfamiliar repository file) |

Exact regexes (`internal/handler/handler.go`):

```
pdiff_patch:  (?:Packages|Sources)\.diff/[0-9.-]+\.gz$
metadata:     (?:^|/)(?:
                Release(?:\.gpg)?|InRelease|
                Packages(?:\.(?:gz|xz|bz2))?|
                Sources(?:\.(?:gz|xz|bz2))?|
                (?:Packages|Sources)\.diff/Index|
                Contents-[a-z0-9]+(?:\.(?:gz|xz|bz2))?|
                Translation-[A-Za-z0-9_]+(?:\.(?:gz|xz|bz2))?
              )$
```

A path with an uppercase or hyphenated `Contents-<x>` segment (e.g.
`Contents-EXTRA`, `Contents-non-free`) does NOT match the metadata
regex and is classified as `other`. Same for any `Translation-*`
filename that contains a character outside `[A-Za-z0-9_]`.

Classification is a pure-text predicate — no DB lookup, no allocation
beyond the regex match. Order matters in the implementation:
extension-suffix checks run before regex matches for the metadata and
pdiff-patch shapes.

## `validated_hash` (SPEC6_5 §2.3)

Boolean. Present as `true` when the served bytes correspond to a
successful SHA-256 match against a `package_hash` row's declared
digest. Absent otherwise — including the trust-upstream path where no
`package_hash` row existed for the request's canonical (scheme, host,
path).

Pairs with `acu_serve_hash_validated_total{outcome=match|mismatch}`
(SPEC6_5 §10.3). One **validation event** increments the counter; one
or more **request log lines** may then carry `validated_hash=true` for
that event:

- A direct hit-path validation increments once and logs once.
- A miss-path fetch + validation increments once (at the leader) and
  may log multiple times: the leader's log carries `validated_hash`,
  AND every singleflight waiter that joined on the same key receives
  the same validated result and also logs `validated_hash=true` —
  including `outcome=hit_coalesced` lines (`internal/handler/handler.go`
  serveCacheMiss / singleflight waiter path).

Operators alarming on validation rate should read the counter, not
count log lines. Mismatch sites emit a `serve_hash_mismatch` Warn and
increment `outcome=mismatch`; the corresponding request log line does
NOT carry `validated_hash` (mismatch is a failure, not a successful
validation).

## `architecture` (SPEC6_5 §2.3)

String. Present when extractable from the path:

- `/binary-<arch>/` segment in the path → captures `<arch>` (e.g.
  `amd64`, `arm64`, `armhf`, `i386`, `ppc64el`).
- `path_class` is `source_dsc` or `source_tarball` → literal `source`.
- Path contains `/source/` → literal `source`.
- Otherwise absent.

Drives no Prometheus label by design — operators correlate `path_class`
+ `validated_hash` against per-arch population through the
`acu_package_hash_rows_by_kind{kind}` gauge and the `repo_coverage`
status surface (SPEC6_5 §2.4).

## `package_name` (SPEC6_5 §2.3)

String. Present when:

1. `validated_hash` is `true` for this request, AND
2. The matching `package_hash` row carries a non-empty `package_name`
   (Phase 3 v3 schema — empty for pdiff patches and legacy pre-v3
   rows).

Absent otherwise. Best-effort: a `.dsc` validated against a Sources
stanza carries its `Package:` field; a pdiff patch validates against
a row with empty `package_name` and so omits the field.

## Outcome values

The `outcome` field's closed value set is locked by SPEC §10 and not
re-enumerated here. The values are listed at the SPEC anchor.

### Adoption outcomes (not the request line's `outcome`)

The flat-repository work (spec C5/C7) adds values to the **adoption**
outcome — the metric label `acu_adoption_total{outcome}` (and
`acu_adoption_duration_seconds{outcome}`) and the admin JSON field
`recent_adoptions[].outcome` — never to the `request` line's `outcome`
above: `refused` (a refusal state; the `reason` says which),
`release_date_in_future`, `timed_out` (`adoption.max_duration` reached
before the downloads finished, or the commit hit its 5-minute bound; a
deadline that passes while the adoption waits in the flip barrier is not
`timed_out`) and `panicked` (the adoption goroutine panicked; recorded with
reason `panic`). An adoption ended by shutdown, in the flip barrier or
before it, is not an outcome: it is logged as
`adoption_abandoned_at_shutdown` and counted nowhere.
It also adds the counter `acu_adoption_refused_total{reason}` (one per
`adoption_refused` line, by refusal reason: the eight states that line
lists, `signer_downgrade` among them, so a possible strip can be alerted on
apart from a flapping mirror), the gauge `acu_adoption_failing_suites`
(suites whose latest adoption failed, refusals excluded; 0 while adoption
is disabled) and the
gauge `acu_freshness_waiting_for_slot` (suites waiting for an adoption
slot). The flip barrier (spec C8) adds one unlabelled counter per
residual — `acu_flip_hold_skipped_total` (a flip that waited 60 s for the
hold token and committed without a hold),
`acu_flip_quiet_cut_short_total` (a hold that committed 15 s in, before
its suite was quiet: an `InRelease`/`Release` response still being sent
then, or finished within `flip_quiet_period`, may straddle; the held
requests got the new snapshot), `acu_flip_hold_expired_total` (a hold
that reached its 20 s bound before its commit finished: its held requests
were answered from the old snapshot),
`acu_flip_waiters_over_cap_total` (an anchor request answered at once
because 256 already waited in a hold) and
`acu_flip_slow_anchor_reads_total` (an `InRelease`/`Release` response
that took 30 s or longer to send) — `acu_flip_gate_panics_total` (a
panic recovered in the barrier's hold-expiry timer: a bug, please report
it) and the unlabelled gauge `acu_flip_barrier_active` (flips in the
barrier now: waiting for quiet or for the hold token, holding, or
committing). Retained by-hash adds `acu_serve_byhash_displaced_total{host}`
(by-hash requests served from a displaced snapshot). Suite rows (spec C3)
add `acu_suite_seed_rejected_total{host}` (refusals at the
`freshness.max_suites` caps that reached the database: at most one per
suite per 10 minutes — per minute for a refusal while every eviction
candidate was busy — unless the rejection cache, which holds 4,096 suites,
had to clear itself) and the unlabelled gauge `acu_suites_seed_rejected`
(suites refused within the last 10 minutes, or the last minute for a busy
refusal; updated within a minute). The
scheduler adds the unlabelled counter `acu_freshness_unlogged_panics_total`
(recovered panics — of a freshness check (scheduled or client-triggered),
a scheduler tick, the start-time retry spread, an adoption, its counters
and admin ring event, its failure record, the adoption heartbeat, a repair
or reconcile, a suite reaper run or `POST /forget` — that could not be
logged because reporting them panicked too, or that struck the counting
itself, and a `reconcile_snapshot_read_failed` line whose logging
panicked while `POST /reconcile` held the suite: a bug, please report
it).
`acu_adoption_duration_seconds` includes the barrier's wait (at most
140 s). Eager adoption (spec C4, C10) adds `acu_repair_deferred_total{host}`
(repairs and reconciles of an unchanged suite deferred because no adoption
slot was free; they run on a later unchanged check),
`acu_repair_yielded_total{to}` (repairs and reconciles that stopped so
that a new release could be adopted, `to="adoption"`, or noticed,
`to="check"`; see `repair_yielded`) and
`acu_strict_adoption_waits_total{host}` (unvouched `.deb` requests that
waited — at most 15 s, and never past 25 s after the request arrived — for
a signed adoption running on their host before strict mode decided; the
wait is part of the request line's `duration_ms`). Suite reaping (spec C9)
adds the counter `acu_suites_reaped_total{reason}` (suites the suite
reaper deleted, by `reason`: `idle`, `non_canonical`, `junk`, settled
reaps included; see `suite_reaped`), the unlabelled gauge
`acu_suite_reaper_last_run_unixtime` (when the suite reaper's last
completed run ended, as a Unix time — see `suite_reaper_run_complete`;
it has no series until the first, an hour after the start; a run whose
listing failed, that panicked outside a suite's hold
(`freshness_check_panicked` with `where=reaper` and empty suite fields)
or that a shutdown cut short logs no run line and leaves the gauge as it
was. The reaper liveness alert:
`absent(acu_suite_reaper_last_run_unixtime)` held by a Prometheus
`for: 3h`, or `time() - acu_suite_reaper_last_run_unixtime > 3 * 3600`.
Runs are hourly, the first an hour after the start, so the gauge's age
peaks near one hour and its absence after a restart lasts about one; one
failed run makes either about two, which does not page, whatever the
runs' durations and the scrape timing, and a reaper that stopped
completing runs pages within about three hours. The
age leg alone never fires for a reaper that has not completed a run
since its start) and the counter `acu_gc_retired_reaped_total` (retired
snapshots that snapshot GC deleted: those of reaped, forgotten and
evicted suites, those the upgrade's trust audit quarantined, and the
displaced snapshots beyond `gc.keep_displaced` a startup or periodic pass
retired — these last counted twice: in `displaced_reaped` (and
`acu_gc_displaced_reaped_total`) when retired, in this counter (and
`retired_reaped`) when deleted, normally by the same pass), whose
per-pass count the `gc_run_complete` line carries as `retired_reaped`
(the startup pass, which runs as soon as the listeners open — since
2026-11-11; only its pool scan runs before them — retires the
displaced snapshots beyond `gc.keep_displaced` as a periodic pass does,
counted in `displaced_reaped`, and deletes the retired snapshots within its
snapshot pass's share of `gc.max_tick_duration`, counted here, since
1.1.0's fix of issue #14; what it leaves goes to the retired runs —
`gc_retired_run_complete`, below — and the periodic passes; a retired
snapshot never adopted whose heartbeat went stale it deletes as it does
any abandoned adoption candidate, counted in
`orphan_candidates_reaped`), as does the `gc_retired_run_complete`
line. Snapshot GC's sub-job D adds the counter
`acu_gc_package_list_rows_deleted_total`: the package rows it deleted, of
package lists no suite names any more, in the startup pass, the periodic
passes and the retired runs, after sub-job C. A suite's package rows are
one list; an adoption that changed little updates it in place and leaves
sub-job D nothing, while a first adoption's successor, a publication that
changed most of a suite, a removed suite and a quarantined snapshot each
leave one whole list. (Before schema 11 the counter was
`acu_gc_displaced_package_rows_deleted_total` and every adoption left a
list: the displaced snapshot's.)
`gc_run_complete` and `gc_retired_run_complete` carry each run's count as
`package_list_rows_deleted`. `gc_run_complete` also carries
`representation_rows_pruned` and `representation_prune_ms`: the stored
upstream dates (`representation_metadata` rows) no URL or snapshot owns any
more that the blob pass's once-a-run prune released (at most 10,000 a run),
and how long the prune took, its wait for the database writer included
(both 0 when the blob pass ran no prune: its share of
`gc.max_tick_duration` was spent, or the database writer, busy, never
started the prune before the pass's deadline). The counter
`acu_gc_representation_rows_pruned_total` adds them up, and the prune's
duration is the `pass="representation_prune"` sample of
`acu_gc_pass_duration_seconds{phase,pass}` (inside the same run's
`pass="blob"` sample). The counter `acu_gc_pass_failures_total{pass}`
counts the failed GC passes, one per pass per run however many of its
sub-jobs failed: `url_path`, `snapshot` and `blob` (each logged as
`gc_tick_failed`, in a startup or periodic run, which then lists it in the
status page's `gc.last_run_failed_passes` and turns the GC vital crit),
`retired` (a retired run that logged `gc_tick_failed`) and `pool_scan` (the
startup pool scan, whose failure main logs as `gc startup pass failed`, before
the listeners open); a
pass that only a shutdown stopped, or that reached its deadline, is not
counted. Alert on `increase(acu_gc_pass_failures_total[1d]) > 0`. Flat repositories (spec C4) add
the counter `acu_anchorless_sniff_rejected_total{host}`: an anchorless
refresh's 200 whose body failed the flat index check for the file's name
(an HTML page, say), so the cached file stays (see the `anchorless_*`
results below).

The `freshness_check` line's `result` gains `changed_deferred` (upstream
still serves content whose adoption failed or was refused; the field
`reason` says why it is held back) and `changed_queued` (no adoption slot
was free; the suite waits for one and is re-checked as soon as one is
released; a client-refused change is picked up by the next tick, see
*Capacity and fairness* in configuration.md).

Eager adoption (spec C4) adds `first_adoption` (a suite without a snapshot
found its anchor and starts its first adoption; `form` is the form found,
and `upstream_status` is 200, the answer of the anchor the form was found
by — the absent probes before it are not logged),
`first_adoption_queued` (the same, waiting for an adoption slot),
`form_changed` (an adopted suite starts adopting another anchor form: a
detached suite whose upstream now serves `InRelease`, a suite whose
current anchor stayed absent and whose upstream serves the other signed
form, or an unsigned suite that gained a signature; `changed_queued` when
no slot is free) and `anchor_absent` (the current snapshot's anchor is
absent upstream: `upstream_status` is the absent answer — 401, 403, 404,
410, or 200 for a body that is not that file — and `reason` is
`anchor_absent`; the snapshot keeps serving; also a detached suite whose
changed `Release` comes without its `Release.gpg`, `upstream_status` then
being the `Release.gpg`'s answer). `form` also takes the value `unsigned`.
A suite without a snapshot that no client asked for in the last 7 days, or
whose anchor files — and, for a flat suite, root `Packages`/`Sources` —
only the cache itself fetched, is dormant: its checks
make no request and log no `freshness_check` line. Neither do the checks
a failure or refusal record paces: those of a suite without a snapshot
whose record is not due yet, within `periodic_refresh` of its last check,
and those of an adopted suite in `anchor_absent` before its retry time.

Flat repositories (spec C4 Dispatch 3–4) add `anchorless_refreshed` and
`anchorless_unchanged`, with `form` `anchorless`: a flat suite without a
snapshot whose upstream serves neither `InRelease` nor `Release`, and that
the cache has never seen signed (no signed-seen record for its path, no
cached `InRelease` or `Release.gpg` of it or its `./` twin that passes its
check, under either scheme, and no adopted signed snapshot), revalidated
its cached `Packages*`, `Sources*` and `Contents-*` files, in that order —
one conditional GET each, with the validators stored with the file, at
most two bodies in memory at once for the whole process. A 304 keeps a
file; a 200 replaces it when its body passes the flat index check for the
file's name (a 200 with the bytes already cached stores only its new
validators) and keeps it otherwise (counted in
`acu_anchorless_sniff_rejected_total{host}`), except that a plain
`Contents-*`, which has no such check, is deleted when its bytes changed
(the next client request fetches it); 404 and 410 delete the file, and so
does a 200 over 64 MiB, so that the next client request fetches it in full
(no content answer; the over-cap WARN below names the file); 401, 403 and
any other end — a 5xx, a transport error, the check's deadline — keep it.
The suite's cached `InRelease` and `Release` that the check's probes found
answering 404 or 410 are deleted too, and so are those found answering 401
or 403 when one of the check's index requests got a content answer (the S3
and CloudFront answer for a missing file); a delete — and a replace —
skips a file whose cached bytes a client's fetch replaced after the check
read them, before its probes. `anchorless_refreshed`: at least one file
was replaced or deleted; `anchorless_unchanged`: none. Both carry
`rows_replaced` and `rows_deleted`, how many cached files the check
replaced and deleted (a replace or delete skipped because a client's fetch
replaced the file counts in neither); no other `freshness_check` line
carries them, the knob-off `changed_deferred` below included.
`upstream_status` is the `Release` probe's absent answer. The check is
answered — a success — when at least one file got a content answer (a 304
to a request with validators, a 200 stored or identical to the cached
file, a 404 or 410), or when the suite has no cached index file to ask
for: it clears the suite's failure or refusal record (an `anchor_absent`
an earlier check left) and its pending change, and the suite is next due a
`periodic_refresh` later. When its requests got no content answer — a
sniff-rejected 200 (an HTML page: a captive portal, even one whose page is
what the cache holds), a changed plain `Contents-*`, a 200 over 64 MiB,
401, 403, or no answer at all — the check fails
instead (`freshness check failed`, `form` `anchorless`) and backs off; so
does one whose delete failed when its 404s and 410s were its only answers
(see `freshness_delete_anchorless_rows_failed`).
With `adoption.adopt_unsigned` off, such a suite is refused instead:
`result=changed_deferred`, `form=anchorless`, `reason=unsigned_disabled`;
no index file is requested and nothing is deleted, and its record paces it
(a success, logged `adoption_refused` as every refusal is, as for an
unsigned candidate). A flat suite the cache has seen signed is the failed
check and `anchor_absent` record it was, whatever the knob.

## Repositories that want credentials (`[[upstream_auth]]`)

These apply to requests and background work in the scope of an
`[[upstream_auth]]` rule ([configuration](configuration.md#upstream_auth-repositories-that-want-credentials)).
Nothing here is emitted without such a rule. A client's `Authorization`
header never appears in any of it, nor do the cache's own credentials from a
`credentials_file`.

**The request line** of a request checked with upstream carries `auth_check`
(see above) and one of these `outcome` values when the check ended the request:

| `outcome` | `status` | `upstream_status` | Meaning |
| --- | --- | --- | --- |
| `auth_denied` | `401` or `403` | the same | Upstream refused this client. The response carries upstream's `WWW-Authenticate`. |
| `auth_check_failed` | `502` | `0`, or upstream's `5xx` | The check could not be made (transport error, the check's deadline, which covers the wait for a check slot as well (`auth_check_slot_timeout=true` when it ran out there), `407` from `upstream.proxy`), or upstream answered `5xx`. `Retry-After` is set; no cached copy is served. |
| `upstream_status` | the `4xx` | the same | Upstream answered the check with another `4xx`, passed on. |
| `forbidden`, `client_canceled`, `bad_request` | | | As for any request: the check's target is in `upstream.deny_target_ranges` (`403`); the client left; the request had more than one `Authorization` header or one over 8 KiB. |

A request the check allowed continues and ends with the outcome it would have
had without the check (`hit`, `miss`, ...), plus `auth_check=allowed`. The
upstream request of a check appears as an `upstream_response` line with
`purpose=client_auth_check`.

**Event.**

| Event | Level | Fields | Meaning |
| --- | --- | --- | --- |
| `upstream_auth_needs_credentials` | WARN | `canonical_scheme`, `canonical_host`, `path_prefix`, `suite_path`, `upstream_status`, `have_credentials`, `suppressed` | A freshness check of the cache's own for a file of `suite_path` was answered `401` or `403` inside the rule's scope. Nothing was deleted or recorded absent: the cache holds no credential upstream accepts. An adoption member's `401` or `403` does not log this; it fails the adoption, as before. Recovery downloads and hot prefetch do not log it either. `have_credentials` is whether the rule has a `credentials_file`. At most one line per rule per minute; `suppressed` counts the lines left out since the previous one. Also sets `last_rejected_at` of the rule in the status output. |
| `upstream_auth_credentials_reloaded` | INFO | `path` | A rule's `credentials_file` changed (its size or modification time) and was read again; the cache's requests in the rule's scope use the new credentials from now on, and the rule's `credentials_loaded_at` in the status output moves. `path` is the configured file; nothing read from it is logged. |
| `upstream_auth_credentials_reload_failed` | WARN | `path`, `err` | A rule's `credentials_file` changed but could not be used: it is gone or unreadable, does not parse, or has no entry for the rule's host. The last credentials loaded stay in use. Logged once per change of the file, not once per request. `err` never quotes the file's content. |
| `upstream_auth_credentials_dropped_on_redirect` | DEBUG | `canonical_host`, `host`, `path`, `reason` | A redirect hop of an upstream request that started with the cache's own credentials (a `credentials_file`) goes without them. `reason` is `left_origin` (the chain left the first URL's scheme, host or port; nothing is sent for the rest of the chain) or `outside_rule` (same origin, but the hop is outside the rule of the first URL, or no stanza of its file matches the hop). `host` and `path` are the hop's (`path` without its query). A `401` or `403` that follows is upstream refusing a request without credentials, not refusing the cache's. Never carries a credential. |
| `upstream_auth_refused_share_retry` | INFO | `canonical_host`, `path`, `upstream_status` | In a scope with `client_auth = "upstream"` and no `credentials_file`, a request waited on another request's download of the same file, and upstream refused that download (`upstream_status` is `401` or `403`): it carried the other client's header. This request downloads once more, sharing that download with the other requests that waited. Its own request line follows with the result. Never carries a credential. |
| `adoption_hot_prefetch_skipped_client_only_scope` | DEBUG | `adoption_id`, `canonical_host`, `suite_path`, `snapshot_id`, `skipped` | An adoption left `skipped` hot packages out of its prefetch because they lie in a scope with `client_auth = "upstream"` and no `credentials_file`: the cache has no credential of its own to fetch them with. They are not counted in `hot_count` or as failures; a client's own request fetches them. |

**Metrics.**

| Metric | Labels | Meaning |
| --- | --- | --- |
| `acu_upstream_auth_check_total` | `result`, `host` | Client checks. `result` is `allowed`, `denied` or `failed`, as in `auth_check`. `host` is a configured rule's host. |
| `acu_upstream_auth_check_duration_seconds` | `result`, `host` | Histogram of the checks' duration, the wait for a check slot included. |
| `acu_upstream_auth_rejected_total` | `host` | The cache's own freshness checks answered `401` or `403` inside a scope; one per `upstream_auth_needs_credentials` condition, logged or not. An adoption member's `401` or `403` is not counted. |

## Stability guarantees

- The `path_class` enum is closed. Adding a value requires a spec
  amendment (SPEC6_5 §2.3).
- Field names never change without a spec amendment. Field-presence
  semantics (when a field appears vs is omitted) are also locked.
- New fields may be added additively — log consumers parse the keys
  they care about and ignore the rest.

## Operational events

### Upstream transfer accounting and hot prefetch

`upstream_response` is emitted at INFO once per closed upstream HTTP response,
or once when a transport attempt fails before receiving a response. Redirects
and retries each produce their own event. It includes:

| Field | Meaning |
| --- | --- |
| `canonical_host` | Original cache host; unchanged across redirects. |
| `work_id`, `work_kind` | Present on transfers made by a tracked check, adoption, repair or reconcile; link to its busy/progress/lifecycle records. |
| `adoption_id` | Present for transfers inside an adoption attempt; links to its start, finish, and pipeline events. Preserved across redirects and retries. |
| `purpose` | `client`, `hot_prefetch`, `adoption_member`, `conditional` (freshness probes), or `fetch` (other callers). |
| `scheme`, `host`, `path`, `method` | Actual request destination, including a redirect destination. Path is URL-escaped. Userinfo, query strings and headers are omitted. |
| `status` | HTTP response status; 0 when no response arrived. |
| `bytes_read` | Actual upstream body bytes read, including partial, discarded and retried bytes; never the advertised Content-Length or decompressed package size. |
| `duration_ms` | Time from transport dispatch through body closure/final concurrent read. |
| `complete` | Body reached EOF or its known length without a read error. This does not assert hash validation or successful caching. |
| `read_error` | Reading the response body returned an error other than EOF. |

Summing `bytes_read` over these events reconstructs completed upstream traffic
on the same basis as Usage's fetched-byte counter. Zero-byte events include 304s,
rejected/unread response bodies, and dial failures. Transfers interrupted by a
process crash may have no closing event. Logs are emitted with usage collection
disabled too. Aggregate by `purpose`, `canonical_host`, or `path` to distinguish
client demand, metadata updates, and package warming. Do not add the same bytes
again from request or prefetch summary events.

### Adoption lifecycle

These events are enabled at INFO without additional configuration:

| Event | Level | Fields | Meaning |
| --- | --- | --- | --- |
| `adoption_started` | INFO | `adoption_id`, `canonical_scheme`, `canonical_host`, `suite_path`, `form`, trigger and previous-snapshot fields below | One admitted attempt begins. |
| `adoption_finished` | INFO | Start fields plus outcome, timing, traffic, snapshot, member and hot-package fields below | One attempt ends, including failures, refusals, cancellations and recovered panics. |
| `upstream_response` | INFO | Transfer fields above, including `adoption_id` when applicable | One upstream response closes, or an attempt fails before receiving a response. |

`adoption_id` is unique per attempt, including retries that reuse the same
candidate snapshot. It also appears on adoption member, parser, signer-guard,
heartbeat, prefetch, barrier, success, failure and retry-record logs. Separate
repair/reconciliation runs and freshness probes are not adoption attempts.

The start and finish records include:

- `trigger_source`: `client` for a client-driven freshness check, `periodic`
  for the scheduler, `queued` for a scheduler recheck after admission was
  deferred, or `direct` for an explicit adopter call.
- `trigger_reason`: the freshness check result that admitted this attempt,
  such as `first_adoption`, `changed`, or `form_changed`; `explicit_run` for
  direct calls. `trigger_detail` preserves the check's additional reason,
  when present.
- `retry`: true when retrying the same content as the recorded failed/refused
  attempt. This is independent of source: either client or scheduler checks
  can retry. `previous_failures` and `previous_failure_reason` describe the
  existing failure record, even when this attempt has new content.
- `previous_snapshot_id`: the snapshot before adoption, with 0 meaning none.
  `previous_snapshot_known=false` means it has not been read successfully;
  direct calls start with unknown state and resolve it during preparation.

The finish record adds:

- `outcome` and `reason`: adoption outcome/reason categories, plus
  `abandoned_at_shutdown` and `canceled`. Shutdown remains excluded from the
  adoption metrics and admin history. `err`, `member_path` and `detail`
  accompany returned errors; `adoption_panicked` carries the panic diagnostic.
- `duration_seconds`: elapsed monotonic time for the whole attempt, including
  barrier waits and commit. It excludes the earlier freshness check and the
  later failure-record write/backoff. `phase_seconds` breaks it down into
  `prepare`, `verify`, `members`, `parse_indexes`, `hot_prefetch`,
  `prepare_commit`, `flip_wait`, `commit`, and `finalize`. Only reached phases
  appear; phases do not overlap. `last_phase` identifies where execution ended.
- `candidate_snapshot_id`: candidate allocated or recovered, or 0 if none.
  `resulting_snapshot_id`: newly committed snapshot, or 0 if no commit occurred.
  A failure leaves the previous snapshot serving. A panic after a successful
  commit can have both a committed snapshot and a non-success outcome.
- `package_list_write`, only when the attempt committed: how the commit
  wrote the suite's package rows (the hashes it vouches packages by).
  `difference`: only the rows this publication changed, into the suite's
  list in place; the usual case, milliseconds for a large suite.
  `rewrite`: the whole list, as a new one, with
  `package_list_rewrite_reason` saying why: `first` (the suite had no list:
  its first adoption, or the first after a quarantine), `large` (more than
  half the list changed), `list_changed` (the list was written between the
  adoption's read of it and its commit), `no_difference` (the list could
  not be read beforehand: see `package_list_diff_failed`), `mismatch` (see
  `package_list_mismatch`), `disabled`
  (`adoption.write_package_list_differences = false`: no difference was
  asked for). `none`: an unsigned snapshot, which has no
  package rows. `package_rows_added`, `package_rows_changed` and
  `package_rows_removed` count the rows written; a rewrite counts every
  row as added. `acu_adoption_package_list_writes_total{mode,reason,host}`
  counts the same commits. A rewrite is where an adoption's `commit` phase
  and other writes' waits behind `adoption_commit` come from: seconds for a
  suite of tens of thousands of packages.
- `upstream_bytes`, `upstream_responses`: totals of `bytes_read` and response
  events with this `adoption_id`. `member_upstream_bytes` and
  `hot_prefetch_upstream_bytes` split the total by purpose. Includes failed,
  partial, discarded and retried reads; excludes locally reused content.
  Anchor freshness probes happen before adoption starts and remain separate
  `upstream_response` events with `purpose=conditional`. Do not add summary
  bytes to the per-response bytes when computing traffic totals.
- `member_count`, `members_ready`, `members_downloaded`, `members_reused`,
  `members_skipped`: declared metadata members and progress through them.
  Ready members include both downloads and verified local reuse. Counts on
  failure are progress so far, not a claim that a snapshot was committed.
- `hot_count`, `hot_fetched`, `hot_reused`, `hot_failed`, `hot_mismatched`,
  `hot_unattempted`: hot-package prefetch progress. Zero if prefetch was not
  reached; use `phase_seconds` to distinguish that from an empty hot set.
- `writer_wait_seconds`, `writer_ahead`: for how long the attempt had a
  database write queued, and what the database writer ran in that time
  (see [Waiting for the database writer](#waiting-for-the-database-writer)).
  A long `commit` or `prepare` phase with a small `writer_wait_seconds` is
  the attempt's own transaction; with a large one it is a queue, and
  `writer_ahead` says of what.
- `first_seen_seconds`: how long the cache had known of this upstream change
  when the attempt ended — from the first check that saw it, across any
  checks that found no adoption slot or were deferred by a failure record.
  Absent for a direct adopter call, which has no first sighting. On a
  successful attempt it is the time the release spent inside the cache
  before it was published.
- `release_date`, `release_age_seconds`: the `Date` the release declares
  (Unix seconds) and how old that made it when the attempt ended. On a
  successful attempt `release_age_seconds` is how far behind upstream the
  publication was by upstream's own stamp, including the time before the
  cache noticed: the number to look at when a client says an update was
  upstream and not in the cache. Both absent when the `Release` has no
  `Date`. A mirror publishes some time after the `Date` it signs, so a
  healthy cache shows a few minutes here.

Filter by `adoption_id` to reconstruct one attempt, then compare its trigger,
phase times, member/prefetch counts and upstream transfers. A start without a
finish indicates an in-flight attempt, an abrupt process termination, or missing
logs; an attempt in flight for more than a minute also logs
`adoption_in_progress` each minute, with its phase. Logging cannot guarantee a terminal record after SIGKILL or a process
crash. Byte totals cover response bodies observed by the fetch transport, using
the same accounting as usage statistics; they are not a wire-level measurement.

`adoption_hot_prefetch_complete` now separates `fetched` (successful network
downloads) from `reused` (existing pool content rehashed and verified locally).
The invariant is `hot_count = fetched + reused + failed + mismatched + unattempted`.
This event now fires immediately after prefetch, before the flip barrier and
commit, and includes `duration_seconds` for hot-set computation and prefetch.
It confirms completion of that phase; use `adoption_finished` to determine
whether the snapshot was committed.
Older versions counted every successful warm as `fetched` and had no `reused`.
Reuse preserves stored upstream dates and client request timestamps. Corruption
found during reuse emits `pool_corruption_during_adoption` before a repair fetch;
an invalid replacement is discarded and cannot become a successful prefetch.

### Waiting for the database writer

Every database write in the daemon runs on one goroutine, in arrival
order: a client's cache miss, an adoption's commit and a GC batch stand in
the same queue. These fields say, for a write that waited there, what ran
ahead of it.

On `adoption_finished` and `background_work_finished`:

- `writer_wait_seconds`: for how long the work had at least one write
  queued. Two of its writes queued at the same moment count that time
  once, so the value never exceeds the work's duration. It is queue time
  only: the work's own transactions are not in it.
- `writer_ahead`: what the writer ran during that time, by kind of write,
  for example
  `{"gc_retired_snapshots": {"count": 14, "seconds": 9.8}, "adoption_commit": {"count": 1, "seconds": 6.1}}`.
  `count` is operations and `seconds` their run time inside the wait: an
  operation already running when the work's write queued counts once, with
  only the part that came after. A write of the work's own that ran while
  another of its writes still waited is listed too (an adoption's
  `adoption_heartbeat` ahead of its commit). Empty when nothing was ahead.

While a write is still queued, the activity fields of
`adoption_in_progress`, `background_work_in_progress`,
`freshness_check_busy` and `repair_yield_timeout` carry:

- `writer_waiting_seconds`: for how long the work has had a write queued.
- `writer_running`, `writer_running_seconds`: the kind of write the writer
  is running at that moment, and for how long that operation has run —
  which can be longer than the wait. Absent in the instant between two
  operations.
- `writer_ahead`: what the writer has finished since the write queued, as
  above. The operation still running is in `writer_running`, not here.

All four are absent when none of the work's writes is queued.

`database_write_waited` is logged for any write, a client request's
included, that waited two seconds or more:

- `op`: its kind (the table below).
- `waited_seconds`: how long it was queued.
- `started`: `true` when the writer then ran it; `false` when its caller
  stopped waiting first — the request ended, or a GC batch reached its
  pass deadline — and the write was never started for that caller.
- `ran_seconds`: how long its own operation ran. Only with `started` true.
- `ahead`: what the writer ran while it waited, as `writer_ahead`. For a
  write that was not started, the operation still on the writer is counted.
- `suppressed`: at most one line is logged per kind of write in ten
  seconds; this counts the waits of that kind left out since its previous
  line. A stalled writer has many client writes behind it; the work they
  belong to, if any, still reports them in its own `writer_ahead`.
- `work_id`, `work_kind`, `adoption_id`: when the write belongs to an
  adoption, repair, reconcile or check.

A write whose caller stopped waiting only after the writer had started it
is not logged.

The kinds of write:

| Kind | The write |
| --- | --- |
| `adoption_candidate` | An adoption records the release it is about to fetch (its candidate snapshot). |
| `adoption_heartbeat` | A running adoption marks its candidate snapshot as alive. |
| `adoption_blob_heartbeat` | A running adoption marks the files it has fetched as in use, so GC keeps them. |
| `adoption_commit` | An adoption publishes its snapshot: one transaction with every member and package row of the release. |
| `adoption_failure_record` | A failed or refused adoption is recorded for the retry schedule. |
| `adoption_failure_clear` | A failure record is cleared: upstream serves the current snapshot's content again. |
| `adoption_retry_set` | The next retry time of a failure record is moved. |
| `adoption_retry_reschedule` | At start, every failing suite is given one prompt retry. |
| `reconcile_members` | A reconcile adds recovered index files and their package rows to the current snapshot. |
| `repair_member` | A repair adds a file the adoption had skipped to the current snapshot. |
| `repair_retry_bump` | A repair counts one more failed attempt at a skipped file. |
| `repair_retire` | A repair drops its record of a skipped file that upstream turned out not to publish (`compressed_sibling_served`). |
| `check_unchanged` | A check beside a running repair records that upstream is unchanged. |
| `suite_create` | A suite is tracked for the first time. |
| `suite_freshness_update` | A freshness check records its result. |
| `suite_touch` | A suite's last-requested time is updated. |
| `suite_reap`, `suite_reap_url_paths` | An idle suite is removed; its cached paths are removed in batches. |
| `suite_forget` | `POST /forget` removes a suite. |
| `fetched_store` | A client request's cache miss stores the file it fetched, before the body is served. |
| `url_path_put` | A cached path's row is stored or replaced. |
| `url_path_touch` | A cache hit updates the path's last-requested time and count. |
| `url_path_refresh` | A refresh of a suite without an adopted snapshot updates a cached path: its file, or only its validators. |
| `url_path_evict` | A cached path whose file differs from what the current snapshot declares is dropped. |
| `url_path_delete` | Cached paths that upstream no longer serves are removed. |
| `blob_put` | A stored file is recorded. |
| `representation_put`, `representation_prune` | A stored file's upstream date is recorded; GC removes dates no longer needed. |
| `signed_seen_mark` | Suites are marked as having been served signed. |
| `marker_sweep` | Signed-seen markers of suites that are gone are removed. |
| `gc_blobs` | GC deletes a batch of unreferenced files' rows. |
| `gc_snapshots` | GC removes abandoned candidates and retires displaced snapshots. |
| `gc_retired_snapshots` | GC deletes a retired snapshot's rows, a chunk at a time. |
| `gc_package_lists` | GC deletes a package list no suite names any more (a list an adoption rewrote, a removed or quarantined suite's), a chunk at a time. |
| `gc_url_paths` | GC scans and removes a batch of cached paths. |
| `legacy_audit_enqueue`, `legacy_audit_apply` | The audit of snapshots adopted by an earlier version queues its work and applies its decisions. |
| `legacy_metadata_invalidate` | With adoption disabled, a changed release drops the suite's cached metadata. |
| `usage_save` | Usage statistics are saved. |

### Other operational events

Usage statistics add these warning events; see [usage statistics](usage-statistics.md)
for checkpoint behavior and the admin persistence warning.

| Event | Level | Fields | Meaning |
| --- | --- | --- | --- |
| `usage_checkpoint_failed` | WARN | `err` | A periodic usage checkpoint failed or timed out. In-memory totals are retained and the next checkpoint retries the absolute snapshot. |
| `usage_final_checkpoint_failed` | WARN | `err` | The final usage checkpoint after traffic drained failed. Completed operations since the last successful checkpoint will not survive this restart. |

Structured events emitted outside the per-request `request` log line:
goroutine panic recovery, freshness checks that end unknown, adoption
failure and refusal records and their retry schedule, wall-clock step
detection, the startup legacy trust audit, the flip barrier, suite rows
(cap refusals, evictions, reaping and `POST /forget`), a slow shutdown
drain, garbage collection's recovered panics and the HTTP servers' own
diagnostics (logged by `internal/freshness`, `internal/handler`,
`internal/admin`, `internal/gc`, `internal/gpg` for the keyring loader's
file events and the daemon's `main`).

| Event | Level | Fields | Meaning |
|---|---|---|---|
| `startup_preparation_complete` | INFO | none | Startup constructors, certificate setup, cache migrations, trust audit and the startup GC's pool orphan scan have finished; the startup GC pass runs after the sockets open (its `gc_run_complete` line, `phase` `startup`, follows). Application sockets bind next; use `/healthz` to confirm readiness. |
| `acme_renewal_failed` | WARN | `category` (bounded error code) | A managed certificate attempt failed or is deferred; any currently valid certificate remains active. See [server certificate recovery](server-tls.md). No authority response details are logged. |
| `server_tls_reload_failed` | WARN | `detail` (fixed remediation hint) | First failed file certificate reload; retains the previous certificate until expiry. |
| `server_tls_reload_recovered` | INFO | none | File reload succeeded after a failure. |
| `adoption_panicked` | ERROR | `where` (`adoption`, `repair`, `reconcile`, `heartbeat`, `record`), `canonical_scheme`, `canonical_host`, `suite_path` (the suite's scheme, host and path; the scheme tells its `http` copy from its `https` one), `panic`, `stack` (first occurrence per `where` per process only) | A panic inside an adoption, repair, reconcile, heartbeat or failure-record goroutine was recovered; the prior snapshot keeps serving. Only an adoption panic is recorded as a failure (reason `panic`); repair and reconcile panics are logged, not recorded (plan deviation 7). `where=record` is `recordAdoptionFailure`, which writes the spec C7 failure record after an adoption ends. |
| `freshness_check_panicked` | ERROR | `where` (`check`, `scheduler`, `reschedule`, `t1`, `reaper`, `forget`), `canonical_scheme`, `canonical_host`, `suite_path` (the suite the panic struck — the scheme tells its `http` copy from its `https` one; all three empty when the panic names no suite), `panic`, `stack` (first occurrence per `where` per process only) | A panic during a freshness check was recovered. For `where=check` the check counts as failed (`last_check_at` bumped, so the cooldown applies) and also counts as an unknown end: `last_check_at` is bumped and `check_fail_count` extended. The `scheduler`, `reschedule` and `t1` recovers only log; `where=reschedule` guards the start-time retry spread (`rescheduleFailingAdoptions`), and `where=t1` is the handler's client-triggered check goroutine (logged by `internal/handler`). `where=reaper` is the suite reaper: a panic while it held a suite names that suite, the hold is released as the cache then answers (the row gone or not), and the run goes on to its next candidate and its sweeps; a panic elsewhere in a run (the listing, the junk scan, the sweeps; empty `canonical_scheme`, `canonical_host` and `suite_path`) ends the run, and the next run comes as scheduled. `where=forget` is `POST /forget`: a panic while it held the suite names that suite; the hold is released as the cache then answers (the row gone or not), and the panic goes on to net/http, which ends the request without an answer and logs `http: panic serving …` at ERROR (see net/http's own lines below). |
| `freshness check failed` | INFO | `canonical_host`, `suite_path`, `form` (`inline`, `detached`, `unsigned`, `probe` for the probe tree of a suite without a snapshot, or `anchorless` for a flat suite's anchorless refresh), `err`, `result` (always `failed`) | A check ended unknown — a transport error, an error status that is not an absent answer, a success status other than 200 or 304 (a fetch contract violation: `err` says `unexpected success status`), a 304 to a request that carried no validators (adoption enabled; `err` says `304 Not Modified to a request without validators`), or the 2-minute check deadline at the host slot or the request — or found nothing it may adopt: a suite without a snapshot whose upstream has neither `InRelease` nor `Release` (which also records the refusal state `anchor_absent`, shown on the status page) — a flat suite the cache has never seen signed refreshes its cached indexes instead (the `anchorless_*` results); an unsigned `Release` while `adoption.adopt_unsigned` is off is the refusal `unsigned_disabled` instead. An anchorless refresh fails when the requests it sent got no content answer — a 304 to a request with validators, a 200 stored or identical to the cached file, a 404 or 410 (not when its delete failed); a sniff-rejected 200, a changed plain `Contents-*`, a 200 over 64 MiB, 401 and 403 are none (`err` starts `every anchorless index request ended unknown:`, then the decisive reason — the failed delete's when its 404s and 410s were the check's only content answers, the last unanswered request's otherwise — and, when both apply, the other one after `; also `) — or when it sent none and the delete of its cached anchors failed (`err` starts `delete anchorless rows:`), or when its check for signed evidence could not read the cache (`err` starts `re-mark the cached signed anchors:`, or names the read). A check whose probe found a signature but could not record the suite as seen signed fails too (`err` starts `mark the signature seen:`). A shutdown that ends a check — its request, or a cache read or marker write after it — is not a failure: nothing is written or counted (DEBUG only). `last_check_at` is bumped and `check_fail_count` extended, so the scheduler backs off (2 min doubling to 1 h), and `acu_freshness_check_total{result="failed"}` is incremented. With adoption enabled, 401, 403, 404, 410 and a 200 whose body is not the file asked for are answers to an anchor's probe, not failures (the anchor is absent): they never extend the streak (an anchorless refresh's index requests follow the content-answer rule above). |
| `adoption_run_failed` | WARN; INFO when the attempt was refused (outcome `refused`) | `canonical_host`, `suite_path`, `form`, `err` | Backstop line for every adoption attempt that returned an error, so a failure with no categorised line of its own is still visible. A refusal is a state, not a failure, so its line is INFO (`adoption_refused` carries the reason and timing); operators alerting on WARN are not paged for a flapping mirror. |
| `adoption_gpg_failed` | INFO | `canonical_host`, `suite_path`, `err` (the verifier's refusal: the layer and rule and the line or packet it saw, as `armor A4: line 7: 80 base64 characters, the limit is 76` or `packet P2: packet 1: a version 3 signature`, or the issuer key ID of a bad signature, `S1: packet 2, issuer …`, or why S2 counted no trusted packet) | The suite's anchor did not verify, so the attempt fails before anything is downloaded and the suite's current snapshot, if it has one, keeps serving; the reason (`recent_adoptions[].reason`, `adoption_fail_reason`, and `adoption_failing_persistently`'s `reason`) is the one `err` classifies to: `malformed_clearsign` or `malformed_signature` (layers T, A or P: a shape some apt refuses, or outside the cache's canonical grammar, which every apt may accept), `bad_signature` (S1: a known key's signature fails), `untrusted_signer`, `short_keyid`, `ambiguous_keyid`, `no_usable_signature`, `missing_signature`, `unpinned_suite`, or `crypto_verify_failed` (S2 counted none: an expired or revoked key or signature, a key the keyring marks, SHA-1, apt's erasure or a packet sqv does not read). Counted in `acu_adoption_total{outcome="gpg_failed"}` (`unpinned_suite` has its own outcome); `adoption_run_failed` follows it. |
| `adoption_read_prior_snapshot_failed` | WARN | `canonical_host`, `suite_path`, `err` | The adoption could not read the suite's current (prior) snapshot before running Date and rollback checks against it; the attempt fails as `db_failed` and is retried on the normal backoff schedule rather than skipping those checks. |
| `adoption_signer_downgrade` | WARN | `canonical_host`, `suite_path`, `current_snapshot_id`, `current_strong_signer` (the signing key's fingerprint), `new_signers` (the signing keys of the candidate's counted signatures, each one not strong with why; empty for an unsigned candidate), `uncounted_signers` (every other signature of the candidate, by its issuer, `fpr:<fingerprint>` or `keyid:<key ID>`, with why it did not count: `not in the trust set` for a key the keyring lacks or a pin excludes, a discount, a failed verification, or not checked) | The signer downgrade guard refused the candidate (refusal state `signer_downgrade`; `acu_adoption_refused_total{reason="signer_downgrade"}` counts it): the suite's current anchor, verified again now with the same keyring, has a strong signer — a key that `debian:13`, `ubuntu:24.04` and `ubuntu:26.04` all accept — and the candidate has none, the shape of an on-path strip of a vendor's strong signature beside a weak one. Decided after the rollback check (content equal to an older adopted snapshot stays `rollback_refused`) and before any download; the current snapshot keeps serving, and the refused content is retried on the refusal's schedule. It clears by itself when the vendor signs again with a strong key the keyring holds. An `uncounted_signers` entry `not in the trust set` beside the weak signer may be the vendor's rotation to a new strong key the keyring lacks, which a strip does not show. Recourse, in this order (`docs/configuration.md`, *Trust and signer pins*): install the vendor's new key, once confirmed out of band (its announcement, site or key-rotation notice), and restart — the guard stays on; else, having confirmed out of band that the vendor really dropped its strong signer, `POST /forget` the suite (and its `/.` twin and other-scheme copy), which adopts the candidate as a first adoption, or remove the old strong key from the keyring and restart (the host's own apt key directories, so the host's apt loses it too; a bundled key cannot be removed; every suite the key signs loses it; where the strong and weak keys share one key file, that means editing the vendor's file; the refusal keeps its retry time across the restart). `accept_any_signer` would clear it too, by verifying no signature for the host's suites: not a recourse. |
| `adoption_signer_guard_skipped` | INFO | `canonical_host`, `suite_path`, `current_snapshot_id`, `reason` (`anchor_missing`, `anchor_unreadable`, `anchor_too_large`, `anchor_hash_mismatch`: the current anchor's pool file is gone, cannot be read, is over 64 MiB, or holds other bytes; `anchor_unverified`: the verifier refuses the current anchor now, or cannot read it, as for an anchor adopted before the hybrid verifier; `unknown_form`), `err` | The signer downgrade guard could not judge the suite's current anchor and stood down: the candidate, which has no strong signer, is adopted as before the guard (it fails open on its own errors). |
| `adoption_signer_guard_panicked` | WARN | `canonical_host`, `suite_path`, `current_snapshot_id`, `panic`, `stack` | The verifier panicked while the signer downgrade guard verified the suite's current anchor again: a bug, please report it. The guard stands down (an `adoption_signer_guard_skipped` line with reason `anchor_unverified` follows) and the candidate adopts, as on the guard's other errors; the adoption itself does not fail. |
| `adoption_signer_guard_unavailable` | WARN | `verifier` (the verifier's Go type) | Logged once, when the adopter is built, if its verifier does not report an anchor's signers: the signer downgrade guard is then off and stands down for every adoption (nothing fails). The daemon's own verifier always reports them, so in production this line means the wiring changed (a wrapper around the verifier) and the guard must be wired again. |
| `adoption_require_signature_disabled` | WARN | none | Logged at start when `adoption.require_signature = false`: an empty keyring is allowed at startup. Plain-text or malformed `InRelease` files are never adopted as signed metadata either way, and with an empty keyring signed suites cannot adopt until keys are installed or `adoption.accept_any_signer` is set. |
| `keyring_file_skipped` | WARN | `path`, `reason` (`stat_failed`: `err`; `not_regular_file`: `mode`) | At start, a `.gpg` or `.asc` path in a keyring directory that is not a regular file (its stat following symlinks: a FIFO, a device, a directory) or cannot be stat'ed (a dangling symlink) is skipped unopened: a FIFO would block the start, a device would be read to the cap. A symlink to a regular key file is read. |
| `keyring_file_truncated` | WARN | `path` (a key file) or `name` (a key source embedded in the binary), `err` (the offset and nature of the first octets that are no whole OpenPGP packet) | The file's packets are not whole to its end (a truncated download, a line after an armor block's checksum line, bytes appended). The keys before the junk are read; the key whose packets run into it, and whatever follows, are not, as gpgv does not read them. The file itself is refused (`keyring: parse failed; skipping file`) only when that leaves no key. |
| `keyring_key_marked` | INFO | `fingerprint` (a key's or subkey's), `mark` (each reason it is not counted, `; ` apart, a future direct-key expiry with its start), `path` (a key file) or `name` (a key source embedded in the binary) | At start, one line per key or subkey the key reader marks in a file: a revocation, expiry or binding it cannot read, which gpgv honours, so the key does not count (an adoption it would sign is refused `crypto_verify_failed`). Check the key before its vendor's next adoption: it needs the vendor's current key file (`docs/configuration.md`, *Trust and signer pins*). Real keyrings mark very few keys. |
| `adoption_signed_anchor_remark_failed` | WARN; ERROR when a cached anchor's pool file could not be read (a missing file is not an error) | `canonical_host`, `suite_path`, `err` | Before an unsigned adoption's commit, the adopter re-reads the suite's cached `InRelease` and `Release.gpg` (and those of its `/.` twin) to record any signed one (spec C5 safeguard 3), and could not read a `url_path` row or a pool file, or write the record. The adoption is refused `unsigned_downgrade_refused` (fail closed): here that refusal means the cache could not rule out a signature, not that it saw one. It is retried on the refusal's schedule. |
| `adoption_failure_record_failed` | WARN — also when the read that precedes the write finds the suite's row gone, which cannot happen while the check or adoption that writes the record holds the suite (every deleter — cap eviction, the suite reaper, `POST /forget` — holds it too) and so is a bug; DEBUG for a read or a write that a shutdown cut short (nothing is recorded at shutdown) | `canonical_host`, `suite_path`, `err` | The failure/refusal record could not be read or written; the next check may retry sooner than scheduled. |
| `adoption_refused` | INFO | `canonical_host`, `suite_path`, `reason`, `refusal`, `fail_count`, `retry_in_seconds`, `next_retry_unixtime` | One attempt ended in a refusal state, not a failure; logged for every refused attempt, and counted by `acu_adoption_refused_total{reason}`. The states: `upstream_older`, `rollback_refused`, `signer_downgrade` (the candidate lost the current anchor's strong signer: `adoption_signer_downgrade`), `unsigned_downgrade_refused` (the suite was seen signed: decided by the check before a slot is taken, again before any download, and inside the commit), `unsigned_too_large` (decided by the check before a slot is taken, and again before any download), `unsigned_unconfirmed` (an unsigned repository waiting for its second observation), `unsigned_disabled` (`adoption.adopt_unsigned = false`: an unsigned `Release` is not adopted; an unsigned suite already adopted keeps its last snapshot; decided by the check before a slot is taken) and `anchor_absent` (the current anchor is absent upstream, a detached suite's changed `Release` has no `Release.gpg`, or a suite without a snapshot has neither anchor; while a failed adoption attempt's record is active — a lateral move that failed — that record keeps its own reason and retry time instead, and paces the suite the same way). |
| `adoption_deferred` | INFO | as `adoption_refused` | A suite entered the failing or refused state, or its reason changed (not logged on every attempt); the same content is retried at `next_retry_unixtime`, while new content is tried at once. |
| `adoption_failing_persistently` | WARN | `canonical_host`, `suite_path`, `reason`, `fail_count`, `failing_since_unixtime` | The suite's adoption has failed 3, 6, 12, 24, … times in a row. Refusals never reach this (spec C7); see `adoption_refused_persistently`. |
| `adoption_refused_persistently` | WARN | as `adoption_failing_persistently` (`reason` is the refusal reason; `failing_since_unixtime` is when the refusal streak began) | A refusal streak reached 3, 6, 12, 24, … attempts and began at least 24 h ago. A refusal is a state, not a failure, but one that lasts a day may be a silent freeze — a vendor that stops emitting `Date` is refused `upstream_older` forever — so it is made alertable here and on the admin page (`REFUSED 24H+`). A streak start in the future (clock step) restarts the streak, so it is never "old". |
| `adoption_retries_rescheduled` | INFO | `suites`, `spread_seconds` | At start, failing suites were given one retry spread over the refresh interval. Refusals and panicked adoptions keep their schedule. |
| `adoption_retries_reschedule_failed` | WARN | `err` | The start-time retry spread could not be written; failing suites keep their schedule. |
| `publication_latency_settings` | WARN | `periodic_refresh`, `hot_prefetch_budget`, `detail` | Startup reminder that explicit values retain background refresh or prepublication warming longer than one minute. Existing settings are honored. |
| `hot_prefetch_budget_elapsed` | INFO | `canonical_host`, `path`, `snapshot_id`, `err`, `adoption_id` | A best-effort package fetch ended at its warming budget; publication continues. It remains an attempted failure in the existing hot-package summary buckets. |
| `background_work_panicked` | ERROR | `where`, suite identity, `panic`, `stack` on first occurrence | The diagnostic watchdog recovered a panic; its next tick remains armed and work continues independently. |
| `maintenance_probe_stamp_failed` | WARN | `canonical_host`, `suite_path`, `err` | Upstream confirmed the current anchor during maintenance, but recording the check failed. The repair keeps running; the next due probe retries. |
| `adoption_hot_set_budget_elapsed` | INFO | `canonical_host`, `suite_path`, `snapshot_id`, `adoption_id` | Hot-set computation exhausted the warming budget. Publication proceeds without prefetch. |
| `background_work_started` | INFO | `work_id`, `work_kind`, `canonical_scheme`, `canonical_host`, `suite_path`, `phase`, `phase_seconds`, `elapsed_seconds`, `waits` | A repair or manual reconcile starts. |
| `background_work_in_progress` | INFO | Same activity fields | Once per minute while a check, repair, reconcile or suite maintenance holds its suite lock, or a maintenance probe is running beside that owner. `waits` counts outstanding `database_write`, `host_slot`, `maintenance_probe_slot`, `content_lock`, `upstream_probe` and `upstream_fetch` operations (parallel operations can overlap). Runs independently of database heartbeats. While one of the work's database writes is queued, the activity fields also carry `writer_waiting_seconds`, `writer_running`, `writer_running_seconds` and `writer_ahead` ([Waiting for the database writer](#waiting-for-the-database-writer)). |
| `background_work_finished` | INFO | Same activity fields, `adoption_id` for adoption work, `writer_wait_seconds`, `writer_ahead` | A maintenance/adoption lock owner ends, or a check taking at least a minute ends. Includes adoption failure-record work after `adoption_finished`. `writer_wait_seconds` and `writer_ahead` are the work's finished waits for the database writer, as on `adoption_finished`. |
| `database_write_waited` | INFO | `op`, `waited_seconds`, `started`, `ran_seconds` (with `started` true), `ahead`, `suppressed`; `work_id`, `work_kind` and `adoption_id` for a write of tracked work | A database write waited two seconds or more for the writer: whose it was, and what ran ahead of it. See [Waiting for the database writer](#waiting-for-the-database-writer). |
| `freshness_check_busy` | INFO | Activity fields, `reason`, `suppressed` | A check cannot take the suite lock. Names its holder and current phase, once per minute per holder; `suppressed` counts additional busy checks since that holder's previous line. All busy checks count in `acu_freshness_skipped_total{reason,host}`. A transient unregistered owner counts as `suite_lock`; cooldown skips count as `cooldown` without a log per request. |
| `repair_yield_timeout` | WARN | `canonical_host`, `to`, `wait_seconds`; activity fields for a check of the same suite | Cancellation was requested but maintenance had not released its lock/slot after five seconds. This is visible even if the repair never reaches `repair_yielded`. |
| `repair_yielded` | INFO | `canonical_scheme`, `canonical_host`, `suite_path`, `snapshot_id`, `to` (`adoption`: an adoption needed the repair's adoption slots — one of another suite on the same host, or any when the pool was full; `check`: a due probe of the repair's own suite found a changed or inconclusive anchor), `ran_seconds` | A repair or reconcile stopped before it was done so that a new release could be noticed or adopted: it holds its suite's lock and adoption slots while it runs, and a repair heals a snapshot that is already serving. Nothing is recorded against the members it had not finished (being stopped is no evidence about upstream), the ones it had finished stay, and the next unchanged check starts it again. Counted in `acu_repair_yielded_total{to}`. An unchanged anchor probe leaves maintenance running, even across several refresh intervals. A changed or inconclusive probe yields to the ordinary check; competing real adoptions still take priority. |
| `adoption_in_progress` | INFO | `adoption_id`, `canonical_scheme`, `canonical_host`, `suite_path`, `phase` (as `adoption_finished`'s `phase_seconds` keys), `phase_seconds`, `elapsed_seconds` | An adoption attempt has been running for a minute, and for every minute after: where it is. Also includes `work_id`, `work_kind`, and `waits` as above. The watchdog starts before verification and runs independently of database liveness heartbeats. An attempt that ends sooner logs none. `adoption_finished` gives the complete picture; this line is for the attempt that has not finished — a slow upstream, a long flip barrier, a deep write queue. For the last of these it names what the writer is running (`writer_running` and the other [writer fields](#waiting-for-the-database-writer)). |
| `adoption_read_prior_members_failed` | WARN | `canonical_host`, `suite_path`, `snapshot_id`, `err` | The adoption could not read the suite's current snapshot — its member rows, or the `Release` it was adopted from — which together tell it which declared files upstream did not serve last time. It goes on and asks for every member by hash first, then by path, as a first adoption does: slower, never less complete. |
| `adoption_member_retry` | INFO | `canonical_host`, `suite_path`, `path`, `attempt`, `max_retries`, `delay`, `waiting_members`, `err` | A member's fetch failed in a way a mirror mid-sync explains (it did not come, or its size or hash differed) and will be tried again after `delay` (`adoption.member_retry_delay`). The members that failed in a round wait together: one line per member, one delay for all `waiting_members` of them. |
| `adoption_repair_list_failed` | WARN | `canonical_host`, `suite_path`, `snapshot_id`, `err` | The repair decision could not list the snapshot's repairable skipped members; no repair runs this check, the next unchanged check asks again. |
| `freshness_clamp_adoption_retry_failed` | WARN | `canonical_host`, `suite_path`, `err` | A retry time left in the future by a backward clock step could not be clamped; the next check tries again. |
| `freshness_clear_adoption_failure_failed` | WARN | `canonical_host`, `suite_path`, `err` | Upstream serves the current content again but the failure record could not be cleared; the next check tries again. |
| `freshness: adopted suites stale beyond threshold` | WARN | `adopted_stale`, `paced_stale`, `stale_factor`, `refresh` | Logged at each scheduler tick while adopted suites have had no successful check for `stale_factor` × `periodic_refresh` (4 × 15 min by default), or carry a success stamp in the future: the signature of a freeze. Suites in a refusal state that paces them by their record (`anchor_absent`, `unsigned_disabled`) are left out of `adopted_stale` and counted in `paced_stale` instead: such a suite is checked only at its record's retries (up to 75 min apart), so its last success ages on purpose; the status page and `adoption_refused` show them. Not logged while `adopted_stale` is 0, whatever `paced_stale` is. A suite in any other refusal state counts, since its last success ages only when its checks fail. The gauge `acu_freshness_stale_suites{adopted}` counts every stale suite, those included: its `adopted="true"` value is `adopted_stale` + `paced_stale`. With adoption disabled, records are inert, every stale adopted suite counts in `adopted_stale` and `paced_stale` is 0. |
| `freshness: read suite row failed` | WARN | `err`, `canonical_host`, `suite_path` | A freshness check could not read the suite's row: either the existence read a check makes before it takes the suite's lock (a suite is checked only while it has a row), or the full read after it. The check is skipped and writes nothing; the next trigger (a client hit's check or the scheduler) tries again. |
| `freshness_read_anchor_rows_failed` | WARN | `err`, `canonical_scheme`, `canonical_host`, `suite_path` | A check could not read the suite's cached anchor rows (`url_path`). A suite without a snapshot is not probed this time — no request, nothing written; the next check tries again. A suite whose current anchor is absent probes the other forms at their canonical URLs instead. A flat suite without a snapshot has its cached `Packages`, `Sources` and `Contents-*` rows read once, with its anchor rows, before any request — they serve both the test for a client's fetch and the anchorless refresh — and a failure of that read (`err` starts `read flat index rows:`) logs the same line, with the same result. Nothing is stamped, so every check of a suite without a snapshot past the `cooldown` since its last recorded check reads and logs again; none sends a request. A read that a shutdown cut short is not logged here (DEBUG only). |
| `freshness_read_current_snapshot_failed` | WARN | `err`, `snapshot_id`, `canonical_host`, `suite_path` | A check could not read the suite's current snapshot. At the start of an adopted suite's check, which reads it for the suite's anchor form, that is a local fault: no request, nothing written, and the next check reads again. Nothing is stamped, so under a lasting fault every check of the suite past the `cooldown` since its last recorded check — a client's metadata hit, a scheduler tick — reads and logs again; none sends a request. A check whose absent anchor's probe tree found a form it may adopt cannot tell, without it, an anchor that merely came back from new content: that check fails (`freshness check failed`) rather than re-adopting the current content. A shutdown that ends the read is not logged here. |
| `freshness_check_cancelled`, `freshness_check_ended_by_shutdown`, `freshness_check_skipped_no_baseline_anchor_hash`, `freshness_refused_suite_paced_until_retry`, `freshness_deferred_never_adopted_suite_paced_until_retry`, `freshness_never_adopted_suite_dormant_no_recent_interest`, `freshness_never_adopted_suite_dormant_no_client_created_row`, `freshness_anchorless_index_sniff_failed_kept`, `freshness_repair_deferred_no_adoption_slot`, `legacy_trust_audit_cached_anchor_skipped`, `suite_touch_failed` | DEBUG | `canonical_host`; `suite_path`, except for the sniff and the cached anchor, which name their file as `path`; `canonical_scheme` (`freshness_check_cancelled`, whose fields are, in order, `canonical_scheme`, `canonical_host`, `suite_path`); `step`, `err` and `canonical_scheme` (`freshness_check_ended_by_shutdown`, whose fields are, in order, `step`, `err`, `canonical_scheme`, `canonical_host`, `suite_path`); `anchor` (`freshness_check_skipped_no_baseline_anchor_hash`); `reason` (the two `…_paced_until_retry`); `err` (`legacy_trust_audit_cached_anchor_skipped`, `suite_touch_failed`) | Routine outcomes, each named by what its message said before phase H1: `freshness_check_cancelled` — a check's request was cancelled (its context ended, as at shutdown), so it wrote nothing; `freshness_check_ended_by_shutdown` — a shutdown ended the check's local `step`: nothing written, not a failed check; `freshness_check_skipped_no_baseline_anchor_hash` — the suite has no cached hash of its `anchor` to compare with, so the check is skipped; `freshness_refused_suite_paced_until_retry` — an adopted suite its record paces (`reason`) is not probed before the record's retry time; `freshness_deferred_never_adopted_suite_paced_until_retry` — a never-adopted suite whose attempt was deferred is not probed until its record's retry or its next refresh check; `freshness_never_adopted_suite_dormant_no_recent_interest` — a never-adopted suite no client asked for in 7 days is dormant; `freshness_never_adopted_suite_dormant_no_client_created_row` — a never-adopted suite without a client-created anchor or flat index row is dormant; `freshness_anchorless_index_sniff_failed_kept` — an anchorless refresh's 200 for the index at `path` failed its sniff, so the cached row is kept (`acu_anchorless_sniff_rejected_total{host}`); `freshness_repair_deferred_no_adoption_slot` — a repair found no adoption slot and waits for a later unchanged check (`acu_repair_deferred_total{host}`); `legacy_trust_audit_cached_anchor_skipped` — the startup marker pass could not read the cached anchor at `path` and went on without it; `suite_touch_failed` — a suite's client-interest stamp could not be written; a later serve writes it. |
| `index_reconstructed` | INFO | `canonical_host`, `path`, `compressed_path`; `suite_path` during adoption/reconciliation, `snapshot_id` during cached-file recovery | A plain Packages/Sources index was reconstructed from a gzip/xz sibling after its upstream response failed verification. Both representations matched their sizes and hashes from the same Release or previously verified snapshot. `path` is suite-relative during adoption/reconciliation and the requested full path during recovery; `compressed_path` is suite-relative. Added after 1.1.0-rc1 for #32. |
| `adoption_repair_pass` | INFO | `canonical_host`, `suite_path`, `snapshot_id`, `attempted` (the snapshot's records of skipped members the pass tried), `repaired` (promoted into the snapshot: `adoption_member_repaired`), `retired` (after 1.1.0-rc2: records dropped because upstream does not publish the member, `adoption_member_skipped` with `reason=compressed_sibling_served`), `remaining` (`attempted` less the other two: tried again at the next unchanged check, each with an `adoption_member_repair_failed`) | With `adoption.repair_skipped_members`, an unchanged check found records of members the adoption skipped over a failure that may heal, and fetched each again. Not logged when the snapshot has none, or when the pass was cut short (it gave way to an adoption or a check, or a newer snapshot took over). Counted per member in `acu_adoption_member_repairs_total{outcome}` (`success`, `failure`, `not_published`). |
| `index_reconstruction_failed` | DEBUG | Same context as `index_reconstructed`, plus `err` | A compressed-sibling fallback failed. Another supported sibling may still succeed; otherwise the original member failure remains. |
| `adoption_member_mismatch` | WARN | `canonical_host`, `suite_path`, `path`, and `declared_sha256`/`actual_sha256` — or `declared_sha512`/`actual_sha512` when the member's SHA512 is the hash that failed | A member's bytes did not match the hash its `Release` declares (every declared SHA256 and SHA512 is checked), and adoption fails (outcome `member_mismatch`) unless a declared compressed sibling reconstructs the exact plain index (`index_reconstructed`, after 1.1.0-rc1). Mismatched bytes never reach the pool. A pool file reused under its declared SHA256 whose SHA512 differs from the declared one — the `Release`'s two declarations disagree, so a fetch would bring the same bytes — is logged with `declared_sha512`/`actual_sha512`, is not fetched again, and is kept. |
| `adoption_member_skipped` | WARN | `canonical_host`, `suite_path`, `path`, `declared_sha256`, `declared_sha512` (each empty when the `Release` does not declare that hash), `reason`; `upstream_status` (the integer HTTP status, 404 or 410; with the reasons `4xx` and `4xx_index_target` only), `architecture` (the member's architecture; with the reason `arch_not_in_allowlist` only), `detail` (what failed; with the reason `optional_member_integrity` only), `served_as` (the suite-relative path of the compressed sibling whose bytes upstream sent; with the reason `compressed_sibling_served` only) | An adoption left one of the `Release`'s members out of the snapshot and went on: `4xx` — upstream answered 404 or 410 for a member apt can do without (a `Contents-*` the archive ships compressed only, say); `compressed_sibling_served` (after 1.1.0-rc2) — upstream answered the URL of a plain file other than `Packages` or `Sources` with exactly the bytes of the compressed sibling (`served_as`) the same `Release` declares, by its length and every declared hash: the plain file is not published (Apache content negotiation answers `Contents-amd64` with `Contents-amd64.gz` when only the `.gz` exists) and it is left out like one answered 404, with no retry round and nothing left for the repair pass, which logs the same event when it retires a record an earlier version left (`adoption_repair_pass`, `retired`); `4xx_index_target` — the same for a `Packages` or `Sources` index (on a flat suite, its root ones): `apt update` fails for that architecture for the snapshot's lifetime, the snapshot answers its requests 404 (`snapshot_index_target_404`), and the built-in availability guard refuses adoption if every variant of a required index group is absent (see [architecture and member availability](configuration.md#architecture-and-member-availability)); `adoption.required_architectures` can require additional groups; `arch_not_in_allowlist` — `adoption.architectures` leaves the member's architecture out (never requested); `optional_member_integrity` — a member apt does not need for `apt update` failed its fetch or hash check and `adoption.tolerate_optional_member_failures` is on (the default; an index's failure stays fatal), `detail` saying how; with `adoption.repair_skipped_members` such a member — unless its `Release` declares it by SHA512 only — is fetched again by a later unchanged check. A skipped member is never served from the snapshot. Counted in `acu_adoption_members_skipped_total{reason}`. |
| `adoption_reconcile_failed` | WARN; DEBUG for a `decision` that failed before on the same snapshot | `canonical_host`, `suite_path`, `snapshot_id`, `stage` (`decision`: deciding whether an unchanged suite needs a reconcile; `heal`: the reconcile run after an unchanged check; `on_demand`: `POST /reconcile`), `err` | Reconciling a snapshot's declared index files failed — for example a stored anchor that apt's text layer refuses (reconcile reads the anchor's signed text as adoption does) — so nothing was healed this time; it is tried again on a later unchanged check. A failing `decision` is logged at WARN once per snapshot and at DEBUG after, until a decision on it succeeds (a suite's next snapshot warns afresh); `heal` and `on_demand` failures are WARN each time. Every failure, at any level, is counted in `acu_adoption_reconcile_failed_total{stage}`. |
| `reconcile_snapshot_read_failed` | WARN; DEBUG when the admin request's context was cancelled (a client hang-up) | `err`, `snapshot_id`, `canonical_scheme`, `canonical_host`, `suite_path` | `POST /reconcile` could not read the suite's current snapshot to tell whether it is signed; it counts the snapshot as unsigned (the safe direction: it may not take the last free adoption slot, which only a signed snapshot may) and goes on. |
| `legacy_metadata_refresh_failed` | WARN | `err`, `canonical_host`, `suite_path` | Adoption is disabled and a changed anchor could not invalidate its mutable metadata. The check fails and is retried with normal failure pacing. Previously adopted suites are forgotten at startup before requests are served. |
| `adoption_disabled_suites_forgotten` | INFO | `suites` | Startup with adoption disabled automatically forgot this many previously adopted suites before serving requests. Their cached metadata is removed, snapshots are retired for normal GC, and the next requests fetch current files. Each suite also logs `suite_forgotten`. Omitted when no suite needed cleanup. A cleanup failure stops startup and the next start resumes the remaining work. |
| `response_metadata_lookup_failed` | WARN | `err`, `path` | The upstream date for the selected URL and blob could not be read. The response omits Last-Modified and still uses its content ETag. |
| `freshness_read_suite_row_after_panic_failed` | WARN | `err`, `canonical_host`, `suite_path` | After a recovered check panic, the best-effort bump of `last_check_at`/`check_fail_count` could not even read the suite's row; the row is left as it was. |
| `freshness_persist_failure_bump_after_panic_failed` | WARN | `err`, `canonical_host`, `suite_path` | After a recovered check panic, `last_check_at` and `check_fail_count` were bumped in memory but the write failed; the row is left as it was. |
| `clock_step_detected` | WARN | `stamp`, `canonical_scheme`, `canonical_host`, `suite_path`, `stored_unixtime`, `now_unixtime` | A stored timestamp is more than 2 s in the future (the wall clock stepped backwards); the gate treated it as old. Rate-limited to one line per minute, except the suite reaper's reports (`stamp=last_requested_at` and `stamp=last_seen_at` from the reaper, and `stamp=wall_clock`), which it bounds itself and logs directly, so a check's report in the same minute cannot hide them. For `stamp=adoption_next_retry_at` the stamp is not treated as old: it is clamped to now + 1 h. For `stamp=last_requested_at` (a suite's client-interest stamp, read when the suite cap looks for an idle suite to evict, by the suite reaper, and by the check of a suite without a snapshot) the suite is not evicted, nor reaped as idle — a future stamp never counts as idle, though a non-canonical or junk row is reaped regardless (see `suite_reaped`); the reaper reports the furthest such stamp of a canonical suite at the first run that reaps after a start and again only when it changes — and the check counts a stamp up to 7 days ahead as recent interest; further ahead, the suite is dormant until a client asks for it again. For `stamp=last_seen_at` (a signed-seen record's stamp, read once a day by the suite reaper's sweep of records no suite uses; `suite_path` is the record's repository path, the furthest — of records with the same stamp, the first by scheme, host and path — reported at the first sweep after a start — a day after it — and when it changes; "in the future" is measured against the time of the sweep itself, so the records the run's own reaps moved up minutes earlier are no step) the record counts as seen now — it is never swept — and its stamp is left as it is: it ages out only once the clock has passed it (rewriting it to the stepped-back now would lose signed history once the clock is corrected). For `stamp=wall_clock` (the suite reaper; no suite fields) the wall clock moved more than an hour further than the monotonic clock between two of the reaper's runs — a forward step without a restart, as when a virtual machine or a laptop resumes; `stored_unixtime` is where the wall clock should be, `now_unixtime` where it is — and the reaper deletes nothing, no suite and no record, for an hour, and leaves the step out of the records' age for as long as it runs, so the record sweep never deletes a record early because of it; this one is not rate-limited, and is counted in `acu_clock_steps_detected_total` once per detected step. `acu_clock_steps_detected_total` counts detections, not distinct clock steps or distinct stamps: the same future stamp is detected again every time it is read — every check for a future `last_check_at`, every check the cooldown lets through for a future `last_success_at` (a client's check the cooldown turns away does not report it, nor does the scheduler, which reads it as old), every check of a suite without a snapshot for a future `last_requested_at`, and every creation attempt within eight rows of the global cap for the future `last_requested_at` its eviction scan re-reads (the line stays rate-limited) — so alert on its rate, not its value. |
| `legacy_snapshot_quarantined` | WARN | `reason` (`legacy_plaintext`, `malformed_envelope`, `unsigned_declarations`, `unparseable`, `anchor_missing`, `anchor_oversized`, `anchor_corrupt`, `unexpected_form`), `snapshot_id`, `canonical_host`, `suite_path`, `anchor_form`, `was_current`, `anchor_rows_deleted` | The startup trust audit could not prove a pre-upgrade snapshot signed and clean; it no longer serves or vouches, and its suite is served unadopted until it re-adopts. Each quarantine also counts in `acu_legacy_snapshots_quarantined_total` (no labels). For `anchor_corrupt` — the stored `InRelease`'s bytes no longer hash to its recorded SHA-256 — the same transaction also deletes every cached `url_path` row that holds that blob, under any scheme or host (`anchor_rows_deleted` counts them; 0 for every other reason, and for a second snapshot of the same file, whose rows the first one deleted), and the audit removes the corrupt pool file itself (after the batch commits, once no snapshot still queued for the audit names the file: the last one judged removes it), so the next client request fetches a fresh copy from upstream instead of being served bytes apt rejects — also when upstream still serves the same `InRelease`, since the miss path keeps an existing pool file of the same hash (a failed removal: `legacy_anchor_discard_failed`). `anchor_oversized` (an anchor over the audit's 8 MiB read, not proven bad) keeps its rows, as does `anchor_missing` (no bytes to serve: the next request fetches anyway). A pool file that cannot be read is no evidence: the snapshot is deferred (`legacy_trust_audit_deferred`). |
| `legacy_anchor_discard_failed` | ERROR | `snapshot_id`, `canonical_host`, `suite_path`, `blob_hash`, `err` | The startup trust audit could not remove the pool file of an `anchor_corrupt` snapshot (after the quarantine committed), or could not read its queue to tell whether another queued snapshot still names the file (`err` says which; the file is then kept); the quarantine stands and its `url_path` rows are deleted, so a client request refetches the `InRelease` — but if upstream still serves the same file, the fetch keeps the rotted pool file of that hash and serves it. Delete `pool/<first two characters of blob_hash>/<blob_hash>` under the cache directory once the cause (permissions, a read-only mount) is fixed; an eager re-adoption of the suite, with adoption enabled once a client asks, also evicts it (`pool_corruption_during_adoption`). |
| `legacy_trust_audit_deferred` | ERROR | `snapshot_id`, `canonical_host`, `suite_path`, `err`, `stack` (present only for a recovered panic) | A pre-upgrade snapshot's pool file could not be read (not "missing"), or auditing it panicked (`err` carries the panic value); the snapshot is left as it was and retried at the next start. |
| `legacy_trust_audit_progress` | INFO | `audited`, `quarantined`, `deferred` | One batch of up to 100 queued snapshots was audited and committed; the fields are running totals across this start's batches. Logged on the first start after an upgrade, and on later starts while deferred snapshots remain queued or after an interrupted audit. |
| `legacy_trust_audit_completed` | INFO | `audited`, `signed`, `quarantined`, `deferred`, `anchor_markers`, `duration` | The startup trust audit finished (every start; `audited` is 0 once the upgrade queue has drained). |
| `adoption_flip_barrier` | INFO | `canonical_host`, `suite_path`, `snapshot_id`, `outcome` (`held`, `quiet_cut_short`, `hold_expired`, `hold_skipped`, `not_needed`, `commit_failed`, `refused`), `phase_a_seconds`, `token_wait_seconds`, `hold_seconds`, `held_requests` (the last four absent when the barrier was skipped for a first adoption) | An adoption committed behind the spec C8 flip barrier: `held` within its hold, once its suite was quiet; `quiet_cut_short` within its hold at 15 s, before its suite was quiet — the held requests got the new snapshot, a client still reading the old anchor then (or done with it within `flip_quiet_period`) may straddle (`acu_flip_quiet_cut_short_total`); `hold_expired` when the hold reached 20 s before the commit finished — the held requests were answered from the old snapshot (`acu_flip_hold_expired_total`); `hold_skipped` after 60 s without the hold token (`acu_flip_hold_skipped_total`); `not_needed` for a first adoption whose anchor clients were already being served; `commit_failed` when the commit ran and failed — the snapshot did not switch, the timing fields still describe the barrier, and `adoption_run_failed` gives the error; `refused` when the commit refused an unsigned candidate because the suite has signed history (spec C5's recheck inside the commit) — the snapshot did not switch, and `adoption_refused` gives the reason, `unsigned_downgrade_refused`. Not logged when `adoption.flip_quiet_period = 0s`, nor for a flip abandoned at shutdown (`adoption_abandoned_at_shutdown` says so). |
| `adoption_served_anchor_read_failed` | WARN; DEBUG when a shutdown cut the read short | `canonical_host`, `suite_path`, `path`, `err` | Before a first adoption's commit, the adopter could not read the anchor the cache serves for the suite (when clients already get the anchor being adopted, the barrier is not needed); the barrier runs — the safe direction. A missing row is not logged. |
| `adoption_abandoned_at_shutdown` | INFO | `canonical_host`, `suite_path`, `form`, `err` | An adoption was abandoned at shutdown — waiting in the flip barrier (or about to skip it) when the daemon closed the barrier at the signal, or in any step before its commit once the daemon's lifetime context ended: nothing was committed or recorded, the change is adopted after the restart. Not a failure: no `adoption_run_failed`, not counted in `acu_adoption_total` or `acu_adoption_duration_seconds`, not shown in the admin page's recent adoptions. |
| `displaced_snapshot_lookup_failed` | WARN | `err`, `canonical_host`, `path` | Retained by-hash could not read the suite's displaced snapshots; the request is answered 404, as before spec C8. |
| `shutdown_waiting_for_adoptions` | INFO | `waited`, `detail` | Shutdown has waited 2 s for the adoption, repair and reconcile goroutines: a commit already running is never cancelled and may take up to its 5-minute bound; other work stops at its next cancellation point (adoptions in the flip barrier were abandoned at the signal). Logged once per shutdown. |
| `freshness_anchorless_index_over_cap` | WARN | `canonical_scheme`, `canonical_host`, `suite_path`, `path`, `max_bytes`, `suppressed` | An anchorless refresh (spec C4 Dispatch 4) got a 200 over 64 MiB (`max_bytes`) for the suite's cached flat index `path` (its declared `Content-Length` alone suffices: such a body is not downloaded), and the delete that drops the file committed. The file is deleted — unless a client's fetch replaced it meanwhile, which then already holds the current copy — so the next client request fetches it in full and the next check asks with the validators that fetch stored; the answer is no content answer. A delete that fails logs `freshness_delete_anchorless_rows_failed` instead of this line and keeps the file; the next check asks again and logs this line once its delete commits. At most one line a minute for the whole process (a line names one file); `suppressed` counts the over-cap files whose line was held back since the last one. |
| `freshness_delete_anchorless_rows_failed` | WARN | `err`, `canonical_scheme`, `canonical_host`, `suite_path` | An anchorless refresh could not delete the cached files upstream answered 404 or 410 (or a plain `Contents-*` whose bytes changed, a file over 64 MiB, or a cached `InRelease` or `Release` answered 401 or 403 beside an index's content answer); they stay until a later check deletes them. A failed delete is no answer: its 404s and 410s stop counting, so a check they alone answered fails (`freshness check failed`, form `anchorless`; `err` starts `every anchorless index request ended unknown: delete anchorless rows:`, or, for a check that sent no index request, `delete anchorless rows:`). When the check's index requests got no content answer anyway (every one a 5xx, say), `err` leads with their reason instead (`every anchorless index request ended unknown: <file>: …; also delete anchorless rows: …`); when the delete leads, a request that got no answer is named after `; also `. |
| `flat_host_root_unsupported` | WARN | `canonical_scheme`, `canonical_host`, `path`, `suppressed`, `detail` | A client asked for a flat repository's file at the host root (`deb https://host/ ./` or `deb https://host/ /`: `/InRelease`, `/./Packages.gz`, `/by-hash/SHA256/…`; spec C2). Such a repository is no suite: it is served from the ordinary cache (`detail` says so) and never refreshed, adopted or vouched. At most one line a minute for the whole process; `suppressed` counts the requests since the last line. A request to a host the allowlist forbids never logs it (its miss is refused 403). |
| `suite_seed_rejected` | WARN | `canonical_host`, `suite_path`, `cap` (`global_cap`, `host_cap`), `max_suites`, `suppressed`, `detail` | A suite was refused a row by `freshness.max_suites`: it is served but will not refresh; retried after 10 minutes (`detail` = `suite will not refresh`). At the total cap while every suite that could have been evicted was busy — being checked or adopted, or evicted for another new suite — the refusal is transient: `detail` = `eviction candidates busy; retried after 1 minute`, and the suite is retried after a minute. At most one line a minute; `suppressed` counts the refusals since the last line. |
| `suite_evicted` | INFO | `canonical_host`, `suite_path` (the evicted suite), `for_host`, `for_suite` | At or above the global cap, a suite with no adopted snapshot that had not been requested for 24 hours was evicted for a new one; its signed-seen records survive, moved up to the time of the eviction (as for `suite_reaped`). Above the cap (after `freshness.max_suites` was lowered, or after an upgrade) the new suite is still refused (`suite_seed_rejected`) until the table is back under the cap. |
| `suite_caps_exceeded` | WARN | `suites`, `max_suites`, `hosts_at_cap`, `per_host_cap`, `fullest_host`, `fullest_host_suites` | At start, the suite table holds more than `freshness.max_suites` suites (a lowered `max_suites`, or an upgraded cache), or a host holds a tenth of it or more: new suites — for a host at its cap, that host's — are refused. Above the total cap each refused attempt still evicts one suite idle for 24 hours, so the table shrinks back; a host at its cap evicts nothing for its own new suites; its suites go when the suite reaper removes those not requested for `gc.suite_idle_ttl`, or when total-cap eviction for any host's new suite picks one of its idle suites. Not logged for a table at exactly the total cap: that is normal operation for a full cache, where a new suite evicts an idle one (no adopted snapshot, not requested for 24 hours) and is refused only when none qualifies (`suite_seed_rejected`). Logged once per start. |
| `suite_cap_usage_read_failed` | WARN | `err` | The startup check behind `suite_caps_exceeded` could not count the suites; the caps apply either way. |
| `suite_reaped` | INFO | `canonical_scheme`, `canonical_host`, `suite_path`, `reason` (`idle`, `non_canonical`, `junk`), `metadata_rows`, `last_requested_unixtime` (`idle` only, when the suite has one: the client-interest stamp the cutoff judged), `evidence` (`junk` only: the paths of the cached files judged, a list in the order judged — a JSON array under `log.format = json`; under the text format, the default, one bracketed, space-joined string, `[a b]`, so a path holding a space is unambiguous only in JSON), `settled` (present, `true`, only for a settled reap) | The suite reaper (spec C9; hourly, from an hour after the start; a run tries at most 250 `non_canonical` and `junk` suites, first, and at most 25 `idle` ones) deleted a suite: its metadata `url_path` rows (`metadata_rows`, in batches of 1,000, the anchors last), then, in one transaction that re-checks that the suite was not adopted — nor, for `idle`, asked for — since the run listed it, its snapshots (retired: snapshot GC deletes them) and its row. `idle`: no client asked for it in `gc.suite_idle_ttl`; `non_canonical`: a row an earlier release created for a path this version no longer tracks (`metadata_rows` is 0: such a path's cached files are left to `gc.url_path_ttl`); `junk`: a suite without a snapshot whose cached anchor files (`InRelease`, `Release`, `Release.gpg`) all fail their content check — an HTML page, say; a plain `Release` cached as `InRelease` passes — each fetched at least a day ago, whatever its adoption record says — for a flat suite the cache has never seen signed, its cached root `Packages*` and `Sources*` files are judged with its anchor files, and it is junk only when it has at least one such file and each fails its check (an HTML page cached as `Packages.gz`, say); a flat suite seen signed is judged by its anchor files alone. Its signed-seen records survive, moved up to the time of the reap (a later stamp is kept): every suite-row delete — a reap, a cap eviction, a forget that leaves the records — does so, so a record's year (`signed_seen_markers_swept`) counts from the end of its path's tracking; and a suite with an adopted signed snapshot (`inline` or `detached`, not retired) gets its path's record under its own scheme before its snapshots are retired — created if missing, as for a snapshot the upgrade's trust audit could not read yet — so that history survives too. `settled=true`: the final transaction committed but the writer call reported an error, and a fresh read found the row gone — it is a reap all the same. Counted in `acu_suites_reaped_total{reason}`, settled reaps included. |
| `admin_forget_requested` | INFO | `canonical_scheme`, `canonical_host`, `suite_path` | `POST /forget` accepted a request (logged by `internal/admin`): it passed the guard (`X-ACU-Admin: 1`, `Sec-Fetch-Site` and, without `htpasswd_file`, the `Host` check), the 8 KiB body limit and the parameter checks, and the forget starts. A request refused with 400, 403 or 413 is not logged. The outcome follows: `suite_forgotten`, `admin_forget_failed`, `suite_not_forgotten` (DEBUG) for a busy or unknown suite (409), or, after a panic while the suite is held, `freshness_check_panicked` with `where=forget` (a panic before the hold leaves only net/http's ERROR line). |
| `suite_forgotten` | INFO | `canonical_scheme`, `canonical_host`, `suite_path`, `metadata_rows`, `markers_deleted`, `anchor_rows`; `settled` (present, `true`, only for a settled forget, whose line carries `metadata_rows` but not `markers_deleted` or `anchor_rows`) | `POST /forget` deleted a suite as the reaper would, regardless of idleness, and — only when no other suite of the repository path, under either scheme or as its `/.` twin, has a row — `markers_deleted` signed-seen records of the path and `anchor_rows` cached `InRelease`, `Release` and `Release.gpg` of the path and its twin under either scheme. Its request is logged first as `admin_forget_requested`. `settled=true`: the final transaction committed but the writer call reported an error, and a fresh read found the row gone — a forget all the same (the records and cached anchors deleted as above when no other suite of the path has a row; how many is not known); the request is then answered 500 with WARN `admin_forget_failed`, or 503 with that line at DEBUG when the admin listener's shutdown cut it short. |
| `suite_not_forgotten` | DEBUG; WARN for `changed` | `canonical_scheme`, `canonical_host`, `suite_path`, `reason` (`no_suite`: the suite has no row, before the hold or under it; `busy`: the hold was refused — a check, an adoption, a repair or reconcile, or another deleter holds the suite; `changed`: the final delete found the suite's row changed since it was read under the hold, which no writer should do: a bug, please report it) | `POST /forget` deleted nothing and answered 409, whose body tells neither case from the other (spec C9); this line says which. |
| `admin_forget_failed` | WARN | `err`, `canonical_scheme`, `canonical_host`, `suite_path` | `POST /forget` failed on a database error, or its work took longer than 5 minutes, and answered 500. Metadata batches deleted before the error stay deleted (the anchors go last); the request can be repeated (409 then means the suite is gone after all, or busy). A forget whose final delete committed before the error is logged `suite_forgotten` with `settled=true` just before this line when a fresh read then finds the row gone (a read that fails, or lands before a commit still in flight, finds it present: then no such line). Logged at DEBUG instead, and answered 503, when the admin listener began shutting down while the forget ran: shutdown cuts it short. |
| `admin_reconcile_requested` | INFO | `scheme`, `canonical_scheme` (the same value: `scheme` is kept for filters written before `canonical_scheme`), `canonical_host`, `suite_path` | `POST /reconcile` accepted a request (logged by `internal/admin`): it passed the guard (as `POST /forget`'s), the 8 KiB body limit and the parameter checks, and the reconcile is asked for. It is answered 202 when it starts (in the background; a failure logs `adoption_reconcile_failed` with `stage=on_demand`) and 409 when it does not — adoption disabled, the suite busy, unknown or without a current snapshot, or no adoption slot free. A request refused with 400, 403, 413 or 501 is not logged. |
| `signed_seen_markers_swept` | INFO | `count` | The suite reaper's daily sweep (the first a day after the start, then a day apart) deleted `count` signed-seen records whose repository path has no suite row (for it or its `/.` twin, under either scheme) and that were last seen — or a suite of their path last deleted: reaped, evicted at the cap, or forgotten while another suite of the path kept the record — more than 365 days ago, by the clock less the forward steps the reaper detected while running (`clock_step_detected` with `stamp=wall_clock`), so such a step never ages a record. Not logged when it deleted none. |
| `suite_reaper_run_complete` | INFO | `tried`, `reaped`, `markers_swept`, `deferred`, `duration_ms` | A suite reaper run completed (hourly, from an hour after the start): `tried` candidates the run tried within its budgets, a busy one included (`suite_reaper_suite_busy`), `reaped` of them deleted (each with its `suite_reaped` line), `markers_swept` signed-seen records the daily sweep deleted (0 when no sweep was due), `deferred` `true` when a detected forward step of the wall clock held the run back — no reap, no sweep (see `clock_step_detected` with `stamp=wall_clock`). It sets `acu_suite_reaper_last_run_unixtime`. A run whose listing failed (`suite_reaper_list_suites_failed`), that panicked outside a suite's hold (`freshness_check_panicked`, `where=reaper`, empty suite fields) or that a shutdown cut short does neither, so the reaper liveness alert on the gauge — its absence held 3 h, or its age above 3 h, as the gauge's entry under *Adoption outcomes* above says — catches a reaper that stopped completing runs. Logged with `gc.suite_idle_ttl = 0s` too (nothing is reaped then; the daily sweep still runs). |
| `suite_reaper_list_suites_failed`, `suite_reaper_read_suite_row_failed`, `suite_reaper_delete_metadata_failed`, `suite_reaper_reap_failed`, `suite_reaper_list_unadopted_anchors_failed`, `suite_reaper_list_unadopted_flat_indexes_failed`, `suite_reaper_junk_anchor_reads_failed`, `suite_reaper_read_signed_evidence_failed`, `suite_reaper_marker_sweep_failed` | WARN | `err`; `canonical_scheme`, `canonical_host` and `suite_path` for a suite's step; `metadata_rows` (for `suite_reaper_delete_metadata_failed`: rows deleted before the error); `count`, `canonical_scheme`, `canonical_host` and `path` for the junk anchor reads (how many anchor or flat index reads failed in the run's junk scan — a failed read is not remembered, so one unreadable pool file that N suites share counts once for each of them whose scan reaches it, up to N times — and the first: its suite's scheme and host and the file's path); `count`, `canonical_scheme`, `canonical_host` and `suite_path` for the signed-evidence reads (how many flat suites' reads failed in the run's junk scan, and the first); `swept` (records deleted before the error) | A step of a suite reaper run failed. A failed listing ends the run: nothing is reaped and nothing swept (a due record sweep runs at the next run) — except the flat indexes' (read only in a run that holds a flat suite without a snapshot), which leaves every flat suite without a snapshot unjudged as junk for the run; a failed read of whether a flat suite was seen signed (read only for one its anchor files and its index files judge differently) leaves that suite unjudged for the run; any other failed step leaves the rest of the run to go on: a suite whose step failed — a database error, or its work cut short after 5 minutes — keeps its row and is retried at the next run (the metadata batches deleted before the error stay deleted, the anchors last); a pool file that exists but does not read keeps its suite (a missing one is not logged); the junk scan runs again at the next run, the record sweep the next day. A step that fails because the daemon is stopping is logged at DEBUG instead. |
| `suite_reaper_suite_busy` | DEBUG | `canonical_scheme`, `canonical_host`, `suite_path` | A suite the reaper would reap was held — by a check, an adoption, a repair or reconcile, or another deleter (cap eviction, `POST /forget`) — or deleted meanwhile; it is tried again at the next run if it still qualifies, and counts toward the run's budget for its kind (25 `idle` suites; 250 `non_canonical` and `junk` ones). |
| `gc_retired_run_complete` | INFO | `retired_reaped`, `package_list_rows_deleted`, `deadline_reached`, `duration_ms` | Garbage collection deleted the retired snapshots (those of reaped, forgotten and evicted suites, those the upgrade's trust audit quarantined, and the displaced snapshots beyond `gc.keep_displaced` a startup or periodic pass retired but had not yet deleted when it stopped, whether at its deadline or at a shutdown, and those the startup pass's share of `gc.max_tick_duration` left) an hour after the start (after the startup GC pass ended, since that pass runs after the listeners open), then, unless sub-job C ran out of the run's time, the package lists no suite names any more (sub-job D, below), and again every hour, an hour after the previous run ended, whatever it left (issue #14: a sustained rate of displacements no longer outgrows a daily pass; until 2026-11-10's change it repeated only while a backlog lasted). A failed or panicked run comes again an hour later too, so a sub-job that fails at every call logs `gc_tick_failed` once an hour. Logged only when `gc.interval` is longer than an hour (otherwise the periodic passes, an hour or less apart, delete them). `retired_reaped` counts them (and `acu_gc_retired_reaped_total`); a displaced snapshot a startup or periodic pass retired was counted in that pass's `displaced_reaped` (and `acu_gc_displaced_reaped_total`) too, so it counts twice: once retired, once deleted. After them the run deletes the package lists no suite names any more (a list an adoption rewrote, a removed or quarantined suite's): `package_list_rows_deleted` counts the rows (and `acu_gc_package_list_rows_deleted_total`); a run whose retired-snapshot deletion fails goes on to them all the same. `deadline_reached` is `true` when `gc.max_tick_duration` ended the run with some left (retired snapshots or package lists): the next run, an hour later, goes on with them (so a backlog shows as a run of `true` lines, then `false` ones; a quiet cache logs `false` lines with zero counts). The status page's GC figures (`gc.retired_reaped` and the rest) are the last periodic or startup pass's: this run's count does not reach them. Their pool files go at the next blob pass: the next start's or the next periodic pass's. A failed run logs `gc_tick_failed` first. |
| `gc_tick_failed` | WARN | `err` (the failed pass's error; it starts `url_path gc batch:`, `snapshot gc batch:`, `retired snapshot gc chunk:` — sub-job C, in a snapshot pass or in a retired run (`gc_retired_run_complete`) — `package list gc chunk:` — sub-job D, which deletes the package lists no suite names any more, in a snapshot pass or in a retired run — `blob gc batch:`, or `representation metadata prune:` — the blob pass's once-a-tick release of stored upstream dates no URL or snapshot owns any more, run before its first batch; the batches run all the same, and a failed batch's error takes its place) | A garbage-collection pass — of the startup pass, of a periodic tick, or a retired run, which deletes the retired snapshots (see `gc_retired_run_complete`) — failed on a database error while the GC's context lived. Each failed pass logs its own line, as it fails: a tick in which two passes fail logs two, so no failure hides behind another; the snapshot pass's sub-jobs (its batches, sub-job C, sub-job D) and a retired run's (C, D) each log their own, and one that fails no longer stops those after it, so one snapshot pass may log up to three; a shutdown later in the tick hides none; a pass that a shutdown stopped did not fail, and logs nothing here. A failed pass does not end its tick, nor does one that reached its share of `gc.max_tick_duration`: the passes after it run, within their own shares — the blob pass, which reclaims disk, included — and the tick then logs its `gc_run_complete` line, metrics and last-run summary as usual, with what its passes did, so `acu_gc_last_run_unixtime` does not age: this line is the sign. A pass that fails at every tick is retried at every tick, the others running as usual, and the work it does not do waits until its fault is fixed. Sub-job C deletes the oldest retired snapshot first, so one whose chunk fails at every call stops the deletion of every later retired snapshot, the displaced ones a startup or periodic sub-job B retires included — their rows and the blobs they keep stay — until it is fixed; sub-job D, which runs after it, still deletes the package lists no suite names. A shutdown leaves the pass rotation where it was. The startup pass goes on past a failed pass as a tick does, so a daemon restarted more often than `gc.interval`, which never runs a periodic tick, still runs every pass at every start, and logs its `gc_run_complete` line, metrics and last-run summary too; the GC goroutine then logs its first failure once more, as `gc startup pass failed` (not when a shutdown followed within the pass). A failed pool scan, which the startup pass runs before its passes, ends the startup pass before them: none runs at that start, nothing is logged here and no `gc_run_complete`, only `gc startup pass failed`, and the next start runs the scan again. Each failed pass counts once in `acu_gc_pass_failures_total{pass}` (`url_path`, `snapshot`, `blob`, `retired`, and `pool_scan` for a failed pool scan), however many lines it logged, and a startup or periodic run lists it in the status page's `gc.last_run_failed_passes` (the GC vital is then crit until a run in which no pass fails replaces it); a failure logged before a shutdown counts too. |
| `gc_panicked` | ERROR | `where` (`tick`: a periodic GC tick; `startup`: the startup pass; `retired`: a retired run, which deletes the retired snapshots, see `gc_retired_run_complete`; `pool_scan_worker`: one file of the startup pool scan; `pool_scan_producer`: the pool scan's directory walk), `panic`, `stack` (first occurrence per `where` per process only) | A panic in garbage collection was recovered (logged by `internal/gc`; a bug, please report it). A tick's panic ends that tick — its `gc_run_complete` line and last-run summary are not written, so `acu_gc_last_run_unixtime` ages — moves the pass rotation past the pass that panicked, so the passes after it still run, and the next tick comes as scheduled; the startup pass's ends the startup pass, which the GC goroutine logs (`gc startup pass failed`; the listeners are already open since 2026-11-11, so the cache is serving), and moves the rotation past the pass that panicked too; the `retired` run's ends that run (no `gc_retired_run_complete` line), and the periodic ticks come as scheduled; a worker's ends that file's check, which the next start's scan repeats, and the worker goes on to the next file; the walk's ends the walk, and the scan finishes the files already queued. |
| `handler_goroutine_panicked` | ERROR | `where` (`touch`, `seed_rejections`), `canonical_scheme`, `canonical_host` and `path` (`touch` only), `panic`, `stack` (first occurrence per `where` per process only) | A panic in one of the handler's background goroutines — the touch goroutine, or the cap-rejection cache's sweep timer — was recovered (a bug, please report it). |
| net/http's own lines: `http: panic serving …`, `http: TLS handshake error from …` and the like | ERROR on the admin listener; WARN on the proxy listeners | none: `msg` is net/http's text — for a panic, `http: panic serving <client address>: <panic>` followed by the stack | The Go HTTP server's own diagnostics, logged through the daemon's structured log at the level each listener sets (left to itself, net/http would write them through Go's standard log package, which the daemon also sends to its log, but at INFO). On the admin listener every such line is ERROR, above all a handler panic net/http recovered: after a `POST /forget` panic, which is logged first as `freshness_check_panicked` with `where=forget`, the request ends without an answer and gets no `admin_request` line. On the proxy listeners (plain and TLS) they are WARN, a TLS handshake error included. |
| `suite_onboarding_failed` | WARN | `err`, `canonical_host`, `suite_path` | A cache hit on an untracked suite's anchor could not create its row (including the 5 s bound it shares with the backstop that may follow, and a shutdown that cut it short); the anchor is served and the next hit retries. |
| `suite_signed_seen_mark_failed` | WARN | `err`, `canonical_host`, `suite_path` | A suite's row was created, and one of its cached signed anchors changed between the handler's read and the creating write (or the handler could not read it: `suite_cached_anchor_read_failed`), so it was marked afterwards — and that write failed, or ran out of its 5 s bound. The startup pass marks it at the next start. (Every other mark is part of the write that creates the row or stores the anchor.) |
| `suite_file_head_read_failed` | WARN | `err`, `canonical_host`, `suite_path`, `path` | A suite file just fetched on a miss could not be read back from the cache's pool for its content check (a local disk fault). For a signed anchor (`InRelease`, `Release.gpg`) the miss fails — 502 with `Retry-After`, request outcome `cache_write_failed` (and ERROR `cache write failed`), no body, nothing stored — because the anchor must not be served before its suite is marked as signed; apt retries. Any other suite file (`Release`, a flat index) is stored and served, but creates no suite row and re-stamps none. |
| `suite_cached_anchor_read_failed` | WARN | `err`, `canonical_host`, `suite_path`, `path` | Creating a suite's row, the handler could not read one of the suite's cached signed anchors (its `url_path` row or its pool file; an absent row is not logged). The row is created anyway, and the anchor is read again and marked right after the write, before the response — also when the client left, or the request is answered from a new snapshot, while it waited for a flip (`suite_signed_seen_backstop_read_failed` if that fails too). Between the write and that mark the suite is tracked with the anchor unmarked; if the mark fails, it stays so until the startup pass at the next start. |
| `suite_signed_seen_backstop_read_failed` | WARN | `err`, `canonical_host`, `suite_path`, `path` | After creating a suite's row, the handler's second read of a cached signed anchor (see `suite_cached_anchor_read_failed`; also run when the anchor changed during the creation) failed — its `url_path` row (within the backstop's 5 s bound, which covers its database steps; after onboarding the bound is shared with the creation, and on a miss it ends at most 25 s after the request arrived) or its pool file (a local read of a few KiB, not bounded); an absent row is not logged. The response is served; the anchor stays unmarked until the startup pass marks it at the next start. |
| `snapshot_release_compat_failed` | WARN | `canonical_host`, `path`, `snapshot_id`, `err` | The selected snapshot's InRelease could not safely produce a compatibility Release or Release.gpg (unreadable, oversized, corrupt, or malformed anchor, or a database error). Returns 502 with Retry-After; never substitutes upstream sidecars. |
| `snapshot_member_blob_missing` | WARN | `canonical_host`, `path`, `snapshot_id`, `blob_hash`, `snapshot_displaced` (present for a displaced snapshot's member) | A snapshot member's pool file is gone: a current member is re-fetched and checked against its declared hash; a displaced one (retained by-hash) answers 404. |
| `snapshot_index_target_404` | WARN | `canonical_host`, `suite_path`, `path`, `architecture`, `snapshot_id`; `reason`, `hint` (when the current architecture filter excludes the requested index) | A client asked an adopted suite for a `Packages` or `Sources` index its current snapshot does not hold (adoption skipped it — `adoption_member_skipped` with `4xx_index_target` — or its `Release` does not list it), and was answered 404 from the snapshot: `apt update` fails for it until a snapshot holds the file. `architecture` is the index's: from its `binary-<arch>/` directory, `source` for a `Sources` index — and for a flat suite, whose root `Packages` have no architecture directory, `all` for a `Packages*` and `source` for a `Sources*`. When the current architecture filter excludes the requested index, the warning gives `reason="arch_not_in_allowlist"` and a `hint` naming the architecture to add before restarting and reconciling. The 404 response body includes the same hint. Counted in `acu_serve_snapshot_index_target_404_total{architecture}`, whose label buckets anything but a known architecture into `other` (the log line keeps the raw path). |
| `pool_corruption_during_adoption` | WARN | a member that declares a SHA256: `canonical_host`, `suite_path`, `path`, `declared_sha256`, `actual_sha256`; a member the Release declares by SHA512 only: `canonical_host`, `suite_path`, `path`, `declared_sha512`, `derived_sha256` (the SHA-256 of the fetched bytes, verified against `declared_sha512`), `actual_sha256`; an anchor or index the adoption stores from memory: `hash`, `actual_sha256`, `context` (`writeBlobBytes`) | An adoption was about to reuse a pool file whose bytes no longer hash to its name (corrupted at rest). The file is evicted and replaced by freshly verified bytes; it is never bound to the snapshot, and the `.deb` hashes it declares never vouch. A SHA512-only member is fetched at every adoption, and an existing pool file under its derived SHA-256 is re-hashed before it is kept. Counted by `acu_pool_corruption_during_adoption_total`. |
| `package_coverage_incomplete` | INFO | `canonical_host`, `suite_path`, `snapshot_id`, `reason`; `directories` (`unsupported_variants`), `no_sha256_stanzas` (`no_sha256`), `skipped_rows` (`all_binary_stanzas_malformed`) | A signed snapshot's package coverage could not be proven complete (SPEC3 §7.5.4), so strict mode (`integrity.refuse_unvouched_debs`) stays off for its host. `reason`: `non_dists_layout` (the suite path is neither `dists/`-shaped nor a flat repository's: no path the cache tracks since flat repositories are adopted), `no_packages_members` (its Release lists no `Packages` index; for a flat suite, no root one), `unsupported_variants` (a directory with a `Packages` index has no variant that was fetched and parsed; `directories` names them), `no_sha256` (spec C5: a `Packages` stanza with a `Filename` but no `SHA256`, for example one that declares only `SHA512` or `MD5sum`; it vouches nothing, and `no_sha256_stanzas` counts the distinct paths), `all_binary_stanzas_malformed` (every binary stanza lacks `Package`, `Architecture` or `Version`). A reconcile that heals `Packages` indexes recomputes the rows for them and may log it too; a reconcile never changes a snapshot's coverage. |
| `source_paths_skipped` | INFO | `canonical_scheme`, `canonical_host`, `suite_path`, `snapshot_id`, `member_path` (the `Sources` file), `count`, `first` | A `Sources` index named source files whose path the cache does not accept — a `Directory`, or a file in it, with a `%`, `?` or `#`, a `.`, `..` or empty segment, or a leading `/` (a file name of `.` or `..`, or with a `/`, a backslash or a NUL byte, or a malformed hash, is dropped as malformed and not counted) — so those files get no hash row in the snapshot (spec C5: `Sources` paths keep the member-path rule): `count` paths, `first` the first of them. The adoption goes on; such a file is served as any unvouched file is. One line per `Sources` file that skipped any, at every adoption: INFO, since the operator cannot act on it. It is logged for every such file, also one whose parse then fails (`source_parse_failed`, below); when the parse fails for another cause — a malformed header, a scan error, the entry cap — `count` covers only the stanzas read before the failure. |
| `source_parse_failed` | WARN | `suite_path`, `member_path` (the `Sources` file), `stage` (`decompress`: its stored file could not be opened, read or decompressed, or was over the 256 MiB cap; `parse`: `ParseSources` refused it), `error` (the key is `error`, not `err`; there is no `canonical_host`) | An adoption could not read or parse one of its `Release`'s `Sources` files: that file's source hashes are dropped and the adoption goes on with binary coverage only — unlike a `Packages` failure, which fails the adoption — so its source files are served as any unvouched file is. The `parse` reasons: `sources: every path refused by validateMemberPath (N skipped)` — the file's stanzas qualify but `validateMemberPath` refused every path (a dpkg-scansources `./pool` repository, whose `Directory` fields start `./`), logged after INFO `source_paths_skipped` for the same file; `sources: no stanza with Package, Directory and a well-formed Checksums-Sha256 entry` — no stanza qualifies (one lacks a field, or every `Checksums-Sha256` entry it has is malformed); a malformed header line; a scan error (a line longer than the 1 MiB scanner buffer, say); the cap of 1,000,000 source entries (`exceeds 1000000 source entries`). Counted, at either stage, in `acu_adoption_sources_parsed_total{outcome="parse_failed"}`. Nothing remembers the failure, so it repeats at every adoption of an affected suite. |
| `adoption_repair_declarations_unavailable` | DEBUG | `canonical_host`, `suite_path`, `snapshot_id`, `err` | A repair of skipped members could not re-read the declarations of the snapshot's `Release` (its stored anchor), so it checks each member against its skip record's SHA-256 alone and writes no SHA512 alias (spec C5); a reconcile reports an unreadable anchor at WARN (`adoption_reconcile_failed`). |
| `package_list_diff_failed` | WARN | `canonical_host`, `suite_path`, `snapshot_id`, `err` | Before its commit, an adoption could not read the suite's package list to work out which rows the publication changed. The adoption goes on and writes the whole list instead (`adoption_finished` has `package_list_rewrite_reason=no_difference`): slower, a few seconds for a large suite, and otherwise the same. |
| `package_list_mismatch` | ERROR | `canonical_host`, `suite_path`, `snapshot_id`, `expected_rows`, `found_rows`, `detail`, `added`, `changed`, `removed` | A defect, to report: the difference an adoption computed between the suite's package list and the new publication did not produce the publication's rows when applied, or was handed to the commit with other rows than it was computed for (`detail` says what did not hold; `expected_rows` is the publication's row count, `found_rows` the list's with the difference applied, when the count was what was wrong; `added`, `changed` and `removed` are the difference's sizes). Nothing is wrong with the cache: the commit undid the difference and wrote the whole list in the same transaction, the adoption succeeded, and the list is exactly the publication's rows (`adoption_finished` has `package_list_rewrite_reason=mismatch`). A database fault during the commit (a full disk, an I/O error) is not reported here: it fails the adoption like any other commit error. Until a fixed release, `adoption.write_package_list_differences = false` makes every adoption write the whole list and ends these. |
| `package_hash_conflict` | ERROR | `canonical_host`, `path`, `declared` (one entry per declaring row — `declared_sha256`, `snapshot_id`, `suite_path`: a flat suite and its `./` twin, or two channels a suffix fallback ties, appear by name); `row_blob_hash` on a cache hit; `fetched` (`false` before a download, `true` after it, then with `observed_sha256`) on a miss | Two or more current signed snapshots of the host declare different SHA-256s for the requested path (spec C6 step 3), so the request is refused — 502 with `Retry-After: 60`, request outcome `package_hash_conflict` — rather than answered with one of them. A flat suite's twins disagree this way, under both, between their adoptions of a `Packages` whose `.deb` upstream rewrote in place (see *Flat repositories* in configuration.md). |
| `package_hash lookup failed` | WARN | `err`, `canonical_host`, `path` | On a `.deb` cache hit the vouching hashes (`package_hash`) could not be read: the cached file is served without the hash check, and strict mode (`integrity.refuse_unvouched_debs`) fails open for it, so a database fault does not refuse every package. A fault of the second read strict mode makes before a refusal, while no signed adoption is in flight on the host, keeps that refusal instead: the `.deb` is refused (502, request outcome `unvouched_deb_refused`). A request whose client left is answered 503 (`client_canceled`) instead, never served, and logs nothing here. |
| `strict-mode coverage lookup failed` | WARN | `err`, `canonical_host` | Strict mode could not read its host's current snapshots and their coverage: it fails open for the request (the `.deb` is served or fetched as if strict mode were off). A request whose client left is answered 503 (`client_canceled`) on the hit path and logs nothing here. |
| `package_hash validate lookup failed` | WARN | `err`, `canonical_host`, `path` | After a `.deb` download the vouching hashes could not be read: the body is kept and served without validation (fail open, as on the hit path). |
| `package_hash_prefetch_lookup_failed` | WARN | `err`, `canonical_host`, `path` | On a miss of a package file, the vouching hashes could not be read before the download. The file is downloaded, and the read after the download decides as this one would have: the hash check and, for a `.deb`, strict mode (`integrity.refuse_unvouched_debs`), which refuses it then (502, `Retry-After: 60`, request outcome `unvouched_deb_refused` with the download's `upstream_status`) or waits for a signed adoption in flight on its host. Only when that read fails too (`package_hash validate lookup failed`) is the file served unchecked. A fault of the second read strict mode makes before a refusal, while no signed adoption is in flight on the host, keeps that refusal instead: nothing is downloaded and the `.deb` is refused (502, request outcome `unvouched_deb_refused`). |
| `shutdown_wait_panicked` | ERROR | `panic`, `stack` | The shutdown drain's wait for the adoption, repair and reconcile goroutines panicked (a bug, please report it); shutdown carries on without waiting further for them. |
| `e2e_commit_delay_enabled` | WARN | `commit_delay` (a Go duration, `45s`; in nanoseconds in JSON), `detail` | Logged once at start, and only by a test binary built with `-tags e2ehooks` (e2e/flat's image, `cmd/apt-cacher-ultra/e2ehooks.go`) when `ACU_E2E_COMMIT_DELAY` is set to a non-empty value and `adoption.enabled = true` (with adoption off the variable is ignored): every adoption commit then waits `commit_delay` first, inside the flip barrier when one runs. A malformed or negative value refuses startup instead (`build adopter: e2e hooks: ACU_E2E_COMMIT_DELAY="…": want a nonnegative Go duration`, followed by the parse error when there is one). A release binary has no such seam, never reads the variable and never logs this line. |
| `apt-cacher-ultra starting` | INFO | the effective configuration (see `cmd/apt-cacher-ultra/main.go`); the flat-repository work adds `adoption_flip_quiet_period`, `freshness_max_suites`, `gc_suite_idle_ttl` and `adoption_adopt_unsigned` | Logged once at start. `adoption_flip_quiet_period` is the configured `adoption.flip_quiet_period`; the flip barrier runs only when it is not `0s` and adoption is enabled. `freshness_max_suites` is the configured `freshness.max_suites`, `gc_suite_idle_ttl` the configured `gc.suite_idle_ttl` (in nanoseconds in JSON; `0s`: suite reaping is off) and `adoption_adopt_unsigned` the configured `adoption.adopt_unsigned`. With adoption enabled, the `phase2 adoption enabled` line that follows lists the adoption settings, `adopt_unsigned` among them. With `[[upstream_auth]]` rules (and only then) the line has `upstream_auth`: one entry per rule with `host`, `path_prefix`, `client_auth` (`none` or `upstream`) and `credentials` (whether a `credentials_file` is configured; never its path or content). |

The scheduler also exports `acu_freshness_pending_suites` and
`acu_freshness_oldest_pending_seconds`, measured from the **first** observation
of unpublished content, across retries. They complement the age of the last
successful upstream check; a reachable upstream does not imply publication.
A pending age above 300 seconds can alert on the desired five-minute target,
but cannot detect an upstream change ACU has not yet observed. Check request
`checked_ago_s`, live work logs and the stale-suite metric for that case.

A probe during repair/reconciliation logs `freshness_check` with
`during_maintenance=true` when the anchor is unchanged; only the check stamps
are updated, guarded by the snapshot ID. Maintenance continues downloading.
If the anchor changes or the probe cannot confirm it, maintenance yields to the
ordinary check. `acu_freshness_pending_suites` and the oldest-pending gauge exclude
policy refusals, counted separately in `acu_freshness_refused_pending_suites`.
The stale-suite WARN repeats only when its count changes or after five minutes.

Budget exhaustion in hot warming is expected: `hot_prefetch_budget_elapsed` and
`adoption_hot_prefetch_partial` are INFO. The latter includes `missing_count` and
at most 20 `missing` paths. `hot_failed` still counts attempted cancellations,
while `acu_hot_prefetch_total{outcome="budget_elapsed"}` distinguishes them from
upstream `deb_failed`. Busy checks against check owners younger than a second are
counted but do not produce an INFO line. Transfers include `work_id` and
`work_kind`, including freshness probes and repair traffic.
