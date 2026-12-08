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

`test.sh` runs each scenario in a subshell: a failed check prints
`FAIL <name>: <reason>` with the daemon's log tail (without the harness's
`admin_request` lines), nginx's access-log tail and the last apt output,
and the next scenario runs. Each passing one prints `PASS <name>`. A
harness line `msg=e2e_harness scenario=<name>` in the daemon's log starts
each scenario; its checks read only the daemon's and nginx's lines after
that mark.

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
| `pool-only-cached` | a second authorized client, fresh lists and archives | the `.deb` line has `auth_check=allowed outcome=hit`; nginx logged this client's `HEAD` with its header, and exactly one `GET` of the `.deb` since the control (the first client's) |
| `pool-only-no-credentials` | a proxied client without `auth.conf.d` | update clean; install exits non-zero with `401`, nothing installed; the `.deb` line has `auth_check=denied outcome=auth_denied status=401`; nginx logged one refused `HEAD` without a header, and no `GET` |
| `pool-only-wrong-credentials` | the wrong password, the `.deb` already cached | install fails with `401`; the `.deb` line `auth_denied`; nginx logged one `HEAD` with the wrong password's header, refused |
| `all-authorized` | `all.test` (client check only: the cache's own requests are refused), one client twice, `apt-get clean` between | both updates and installs clean; the second run's `InRelease` line has `auth_check=allowed upstream_status=304` (a conditional download with the client's header), and its `.deb` line `auth_check=allowed` |
| `all-no-credentials` | a proxied client without `auth.conf.d` on `all.test` | update exits non-zero with `401`; the `InRelease` line has `auth_check=denied outcome=auth_denied status=401` |
| `secret-not-logged` | reads everything the daemon wrote or serves | `s3cret`, the wrong password and the base64 of `bearer:s3cret` and of `bearer:wr0ng-pa55word` (without padding) are in no line of the daemon's whole log (debug level), the status JSON, the status page or `/metrics`; the JSON lists both rules and the log has `auth_check=allowed` lines (the files are not empty), and the same search finds the base64 values in nginx's log and the passwords in the clients' `auth.conf.d` (the search can find them) |
| `daemon-health` | after everything | the daemon still runs and answers `/healthz`; no panic in its log |

### Each `PASS` can fail

Each check was seen to fail, by running a mutated copy of `test.sh` (or
`nginx.conf`) mounted into the built image over the original
(`docker run -v mutant.sh:/usr/local/lib/acu-e2e/test.sh:ro ...`):

| Mutant | Fails |
|---|---|
| the no-credentials client gets the right `auth.conf.d` entry | `pool-only-no-credentials` |
| the wrong-password client gets the right one | `pool-only-wrong-credentials` |
| `all.test`'s no-credentials client gets credentials | `all-no-credentials` |
| `outcome=hit` expected on the first client's `.deb` | `pool-only-authorized` |
| the check's `HEAD` expected without the client's header | `pool-only-authorized`, `pool-only-cached` |
| `outcome=miss` expected on the second client's `.deb` | `pool-only-cached` |
| two upstream `GET`s of the `.deb` expected | `pool-only-cached` |
| `upstream_status=200` expected on the second `InRelease` | `all-authorized` |
| the secret, its base64, or the wrong password written into the daemon's log | `secret-not-logged` |
| nginx without `auth_basic` (an upstream that wants nothing) | both controls; every other scenario `NOT-RUN` |

The control's refusals prove each `401` the daemon passes on is upstream's
own.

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
- The `FROM golang:` line is one of the Go pins that
  `grep -rn "FROM golang:" e2e` finds at a Go bump.
- Phase 2 (the cache's own `credentials_file`) adds its scenarios to
  `test.sh`; `write_config` and `start_daemon` are where a second
  configuration goes.
