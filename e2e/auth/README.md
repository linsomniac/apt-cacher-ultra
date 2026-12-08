# e2e/auth: real apt against repositories that want credentials

This end-to-end test runs real apt clients, through apt-cacher-ultra's
TLS-MITM proxy, against fixture repositories that want HTTP Basic
credentials, on three client images. It is the proof for
`[[upstream_auth]]` with `client_auth = "upstream"`
([configuration](../../docs/configuration.md#upstream_auth-repositories-that-want-credentials);
the design is `docs/superpowers/specs/2026-12-07-upstream-auth-design.md`):
what apt really sends, with credentials from `auth.conf.d`, inside a
`CONNECT` tunnel, is what the daemon checks with upstream. It uses fixtures
only: nothing reaches a live repository.

## Running it

```sh
make e2e-auth                                  # all three images, one after another
E2E_AUTH_IMAGES=ubuntu:24.04 make e2e-auth     # one image
```

| Variable | Default | Meaning |
|---|---|---|
| `E2E_AUTH_IMAGES` | `ubuntu:24.04 debian:12 ubuntu:22.04` | the client images to test, in this order; each must be `debian:N` or `ubuntu:NN.NN` |
| `E2E_AUTH_NAME` | `acu-e2e-auth` | the image name and container name prefix: for `debian:12`, image `<name>:debian-12` and container `<name>-debian-12` |

It needs Docker on an amd64 host, and network access only for the image
builds (Docker Hub and the images' apt mirrors). Each image's test takes
about 10 seconds; its first build about 3 minutes (the Go build), later
ones seconds. The images are left behind for the next
run; the containers are removed (`docker run --rm`, and a container of the
same name left by an interrupted run is removed first).

The output ends with one summary line per image, test.sh's own, then the
overall verdict:

```
[e2e-auth ubuntu:24.04    6s] summary: PASS (10 passed, 0 failed, 0 not run): PASS control-pool-only PASS control-all ... PASS daemon-health (build 166s, test 8s)
[e2e-auth] OVERALL PASS (ubuntu:24.04 debian:12 ubuntu:22.04)
```

The exit status is 0 only when every check on every image passed. A
scenario that did not run (`NOT-RUN`) fails its image like a failed one.

## How it works

One container per client image holds everything (`Dockerfile`):

- **nginx** (`nginx.conf`) serves two host names over https on
  `127.0.0.1:443`, with a certificate from a throwaway test CA. A `CONNECT`
  target must be a DNS name on port 443, so both names are served there and
  resolve to `127.0.0.1` through `/etc/hosts`. nginx's access log records
  each request line, its status, the `Authorization` header as it arrived
  (`-` for none) and the user agent.
- **The daemon**, built as released, with `deny_target_ranges = []` (the
  upstream is on loopback), `allowed_host_regex` naming both hosts (a rule's
  host must pass it), adoption on with the fixtures' key, the MITM proxy on,
  one `[[upstream_auth]]` rule per host with `client_auth = "upstream"`,
  and the log at debug level. It trusts the test CA through the system
  trust store (the Dockerfile adds it there).
- **apt clients**, each with its own sources, lists, archives and
  `auth.conf.d` under `/clients/<name>` (`Dir::Etc::netrcparts`), the
  `auth.conf.d` entry root-owned and `0600` as Ubuntu Pro writes its own.
  A *proxied* client sets `Acquire::https::Proxy` to the daemon and trusts
  the daemon's MITM CA only (`Acquire::https::CAInfo`), so a request that
  bypassed the daemon would fail apt's certificate check. A *direct* client
  sets `Acquire::https::Proxy "DIRECT"` and trusts the system store.

`test.sh` runs each scenario in a subshell with errexit live, so both a
failed check and any other command that fails unexpectedly (a helper's
`mkdir`, a `dpkg --purge`) end that scenario as `FAIL <name>: <reason>`,
with the daemon's log tail (without the harness's `admin_request` lines),
nginx's access-log tail and the last apt output; the next scenario then
runs. Each passing one prints `PASS <name>`. Commands that are expected to
fail (an install without credentials, a count of zero) are handled where
they run. Bash ignores errexit in anything run on the left of `||` or `&&`
or in a condition, the subshell's own `set -e` included, so the scenarios
are called bare (the AIDEV-NOTE at `run_body`), and setup checks that a
failing command ends the subshell on the image's bash. A harness line
`msg=e2e_harness scenario=<name>` in the daemon's log starts each
scenario; its checks read only the daemon's and nginx's lines after that
mark.

## The fixtures

`build-fixtures.sh`, at image build time (no key, CA or certificate is
committed):

| Host | Source line | Credentials wanted | Package |
|---|---|---|---|
| `pool-only.test` | `deb https://pool-only.test/ acu main` | Basic, realm `APT mirror`, for `/pool/` only: the shape of Ubuntu Pro's ESM | `acu-pool-only` 1.0 |
| `all.test` | `deb https://all.test/ acu main` | Basic, realm `APT mirror`, for everything | `acu-all` 1.0 |

Both are signed `dists/` repositories (`InRelease` only) with one package,
which installs `/usr/share/acu-e2e/<name>` holding `<name> 1.0`. The user
is `bearer` with password `s3cret`; the wrong password is `wr0ng-pa55word`.
apt reads them from lines such as
`machine pool-only.test login bearer password s3cret`.

## The scenarios

The **control** comes first, with direct apt and no daemon at all. If
either control fails, nothing else runs (`NOT-RUN`): a scenario through the
daemon could otherwise pass for the wrong reason, against an upstream that
wants no credentials or an apt that sends none.

| Scenario | What it does | Evidence it asserts |
|---|---|---|
| `control-pool-only` | direct apt: with credentials update and install; without, and with the wrong password, update and then install | the authorized install's file; nginx logged the `.deb` GET with apt's `Basic` header; the two others' install exits non-zero with `401` in apt's output, nothing installed, nginx logged the wrong password's refused GET |
| `control-all` | direct apt on `all.test`: with credentials update and install; without, update | the install's file; the second update exits non-zero with `401`, and nginx logged the refused `InRelease` GET without a header |
| `pool-only-authorized` | a proxied client with `auth.conf.d` updates and installs | update and install clean, the installed file; the daemon's `.deb` request line has `auth_check=allowed outcome=miss status=200 mitm=true`; nginx logged one `HEAD` (the check) and one `GET` (the download) of the `.deb`, both with the client's own header |
| `pool-only-cached` | a second authorized client, fresh lists and archives | the `.deb` line has `auth_check=allowed outcome=hit`; nginx logged this client's `HEAD` with its header, no `GET` of the `.deb` in this scenario, and exactly one since the control (the first client's) |
| `pool-only-no-credentials` | a proxied client without `auth.conf.d` | update clean; install exits non-zero with `401`, nothing installed; the `.deb` line has `auth_check=denied outcome=auth_denied status=401`; nginx logged one refused `HEAD` without a header, and no `GET` |
| `pool-only-wrong-credentials` | the wrong password, the `.deb` already cached | install fails with `401`; the `.deb` line `auth_denied`; nginx logged one `HEAD` with the wrong password's header, refused |
| `all-authorized` | `all.test` (client check only: the cache's own requests are refused), one client twice, `apt-get clean` between | both updates and installs clean; the second run's `InRelease` line has `auth_check=allowed upstream_status=304`, and its `.deb` line `auth_check=allowed`; in that run nginx logged one `HEAD` (the check) of `InRelease`, 200, and one conditional `GET`, 304, both with the client's header |
| `all-no-credentials` | a proxied client without `auth.conf.d` on `all.test` | update exits non-zero with `401`; the `InRelease` line has `auth_check=denied outcome=auth_denied status=401`; nginx logged the refusal on the check's `HEAD` without a header, and served no request on `all.test` in the scenario |
| `secret-not-logged` | reads everything the daemon wrote or serves | `s3cret`, the wrong password and the base64 of `bearer:s3cret` and of `bearer:wr0ng-pa55word` (without padding) are in no line of the daemon's whole log (debug level), the status JSON, the status page or `/metrics`; the JSON lists both rules and the log has `auth_check=allowed` lines (the files are not empty), and the same search finds the base64 values in nginx's log and the passwords in the clients' `auth.conf.d` (the search can find them) |
| `daemon-health` | after everything | the daemon still runs and answers `/healthz`; no panic in its log |

### Each `PASS` can fail

`mutants.sh`, a maintainer tool that is not part of `make e2e-auth`,
replays the proof that each check can fail. It runs mutated copies of
`test.sh` (and of `nginx.conf`) in an image `make e2e-auth` built, mounted
over the originals, and reports each mutant `KILLED` (the scenario it
names printed `FAIL`) or `SURVIVED`. It exits 1 when any mutant survived,
or when a mutant's sed no longer changes anything because `test.sh` moved
on. Each mutant takes about 10 seconds:

```sh
E2E_AUTH_IMAGES=ubuntu:24.04 make e2e-auth     # the image it uses
bash e2e/auth/mutants.sh                       # every mutant
MUTANTS='safety-false safety-mkdir' bash e2e/auth/mutants.sh
TEST_SH=/path/to/older/test.sh MUTANTS=safety-false bash e2e/auth/mutants.sh
```

The mutants cover:

- **The safety net:** a bare `false` or a failing `mkdir` at the start of a
  scenario, or a failing `chmod` inside the `client` helper, each fail
  their scenario.
- **The premises:** a no-credentials or wrong-password client given the
  right credentials, and an nginx without `auth_basic` (both controls
  fail, everything else `NOT-RUN`).
- **The evidence:** each daemon request-line field and each nginx count
  expected wrongly, plus `has_401` expecting another text.
- **The secret search:** the secret, its base64 and the wrong password
  written into the daemon's log.

Add a mutant for every check added to `test.sh`. The control's refusals
prove that each `401` the daemon passes on is upstream's own.

## Debugging a failure

- The failing check's reason names what was missing; the daemon's request
  lines it read are printed as `daemon: msg=request ...` on success, and
  the log tails follow a `FAIL`.
- To look inside, run the image by hand and keep the container:
  `docker run -it --rm acu-e2e-auth:ubuntu-24.04 bash`, then
  `bash /usr/local/lib/acu-e2e/test.sh; bash` and read
  `/var/log/acu-e2e/daemon.log`, `/var/log/acu-e2e/nginx-access.log` and
  `/clients/<name>/*.log` (each apt run's output).
- A scenario that shows the daemon doing the wrong thing is a finding:
  report it with those three logs; never make the harness work around it.

## Maintenance

- The password is in both `build-fixtures.sh` (nginx's `htpasswd`) and
  `test.sh` (`SECRET`): change both together.
- After editing `test.sh`, run `mutants.sh`: a mutant whose target text
  moved is reported as a no-op, not passed.
- The `FROM golang:` line is one of the Go pins that
  `grep -rn "FROM golang:" e2e` finds at a Go bump.
- Phase 2 (the cache's own `credentials_file`) adds its scenarios to
  `test.sh`; `write_config` and `start_daemon` are where a second
  configuration goes.
