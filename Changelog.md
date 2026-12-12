# Changelog

A brief list of the changes in each release. Add an entry here with each
change; the release notes for a release (in `docs/release-notes/`) give
the detail an operator needs before upgrading.

## 1.1.0

The stable release after 1.0.6. What to do before upgrading is in the [release notes](docs/release-notes/1.1.0.md); every change in detail, the way back to 1.0.x and the new log events and metrics are in the [full release and upgrade notes](docs/release-notes/1.1.0-full.md). The notes of the six candidates, 1.1.0-rc1 to 1.1.0-rc6, are kept in `docs/release-notes/`.

> **The first start after the upgrade can take several minutes before the cache serves requests.** 1.1.0 first migrates its database and checks the snapshots the previous version stored, and its ports stay closed until both are done. It then cleans up in the background, so a large or old cache can be slower and busier on disk for a few minutes more. This is expected: do not restart the daemon or roll back to hurry it (an interrupted migration starts again from the beginning). Follow it with `journalctl -fu apt-cacher-ultra`.

### Highlights

- **Much faster repository updates.** Recording an update in the database writes only what changed: on a production cache the largest suite's commit, which every other database write waits behind, took 0.6 seconds where it took 12 to 24. Adoptions download four files at a time and no longer read `Packages.xz` one byte per system call, a fault that took 38 to 40 seconds of the largest suites' adoptions on a production host. Hot-package prefetch reuses cached content instead of downloading it again.
- **Flat repositories** such as pkgs.k8s.io, NVIDIA CUDA, pkg.jenkins.io and Sublime Text are refreshed, adopted as verified snapshots and vouched for strict mode, like `dists/` repositories. Unsigned, Release-less and SHA512-only repositories are handled too. All of this needs snapshot adoption enabled.
- **New releases reach clients sooner.** An `apt update` asks upstream before it is answered, and the background check runs every minute by default instead of every 15.
- **Repositories that want credentials**, such as Ubuntu Pro ESM, can be served through the MITM proxy with the new `[[upstream_auth]]` table. It is off by default.
- **HTTPS for the cache and admin listeners**, with certificate file reload and automatic ACME certificates (HTTP-01 or DNS-01).
- **Signature checks as strict as apt's own**, and a guard that refuses a repository update that has lost its strong signing key.
- **Garbage collection frees disk again on a busy cache** and no longer holds up every database write while it deletes old snapshots (issue #14).
- **Ubuntu release upgrades and the Debian installer work through the cache**: `do-release-upgrade` (issue #19) and the installer's mirror check (issue #30).
- **For operators:** usage statistics on the admin page, a `/healthz` readiness check on the proxy port, the database on separate storage, client addresses logged behind a trusted proxy, firewalld service definitions, and logs that say what each adoption and each `apt update` did.

### Added

- Flat repositories (`deb <uri>/ /`, `deb <uri> ./`, `deb <uri> binary/`) are tracked, refreshed, adopted and vouched like `dists/` suites. Based on Venkat's (@venkatamutyala) PR #8. [Flat repositories](docs/configuration.md#flat-repositories)
- Unsigned repositories are adopted as unsigned snapshots that are never trusted (`adoption.adopt_unsigned`), Release-less flat repositories are refreshed file by file, and SHA512-only `Release` files adopt.
- A new repository is adopted at its first `apt update`. A request for `InRelease` or `Release` asks upstream first and waits up to `freshness.revalidate_wait` (5 seconds) for a new release to be adopted.
- `[[upstream_auth]]` for repositories that want credentials: check each client's own credentials with upstream (`client_auth = "upstream"`), send the cache's own from an apt `auth.conf` file (`credentials_file`), or both. Requested in issue #37 by @lkco, who confirmed it against `esm.ubuntu.com`. [Reference](docs/configuration.md#upstream_auth-repositories-that-want-credentials)
- HTTPS for the admin and cache listeners: PEM files reloaded when they change, or ACME issuance and renewal with HTTP-01 or DNS-01. Based on PRs #20 and #21 by @lcaflc. [Server HTTPS setup](docs/server-tls.md)
- The signer downgrade guard: adoption refuses a signed `InRelease` or `Release.gpg` that has lost the strong signer its suite's current one has. [Trust and signer pins](docs/configuration.md#trust-and-signer-pins)
- Flip consistency: before a suite switches to a new snapshot, clients that received the old `InRelease` get `adoption.flip_quiet_period` (10 seconds) to fetch its indexes.
- Suite lifecycle: an hourly reaper deletes suites no client has used for `gc.suite_idle_ttl` (30 days), and `POST /forget` removes one suite at once.
- Usage statistics on the admin page and in its JSON: data fetched and served, cache hits and bytes saved (issue #11, @sdh91). [Usage statistics](docs/usage-statistics.md)
- `GET /healthz` on the proxy port for load balancers (suggested by Andy Smith), `cache.db_dir` to keep the database on separate storage (issue #13, @grifferz), `cache.trusted_proxies` to log the client address from `X-Forwarded-For` (issue #15, @grifferz), and firewalld service definitions in the `.deb` (@charlescurley, discussion #31).
- A container image, `ghcr.io/linsomniac/apt-cacher-ultra` (amd64 and arm64), with a `Dockerfile` and Compose examples. Contributed by @Harnas in PR #16. [Docker and Compose](docker/README.md)
- Logs and metrics: each adoption's trigger, phases, reuse and bytes; every upstream response's bytes; what an `InRelease` request was served and how fresh it was; what a database write waited behind; and garbage collection failures. [Log field reference](docs/log-fields.md)
- Tests: real apt clients in CI against every supported repository layout (six Debian and Ubuntu images) and against repositories that want credentials, and before each release a smoke against five live vendors and an apt compatibility check on eleven client images.

### Changed

- The database migrates one way from schema 6 to schema 11, and the first start checks the snapshots 1.0.x adopted before it serves.
- A suite has one package list, and an adoption writes only the rows a publication changed. On a production cache the largest suite's commit took 0.6 seconds where it took 12 to 24. `adoption.write_package_list_differences = false` restores whole-list writes.
- `freshness.periodic_refresh` defaults to `"1m"` (was `"15m"`) and `adoption.hot_prefetch_budget` to `"15s"` (was `"5m"`).
- Adoptions publish sooner: files are fetched four at a time, files caught mid-mirror-sync are retried together, and release checks no longer wait behind repairs. A failed adoption backs off from 2 minutes to an hour instead of retrying at every check, and from 1 minute to 10 when the cause is a mirror mid-sync.
- Hot-package prefetch reuses verified cached content instead of downloading it again, and remembers the packages clients asked for across version changes.
- The ports open only after startup preparation is done, a lock keeps two daemons off one cache, and the startup garbage collection runs in the background once the cache serves.
- The package upgrade restarts a running daemon, and the systemd unit allows six minutes for shutdown.
- `POST /reconcile` requires the header `X-ACU-Admin: 1` and a local `Host`. `adoption.require_signature = false` no longer adopts unsigned repositories; `adoption.adopt_unsigned` does.
- Signature verification follows apt: adoption refuses a signed file whose format a supported apt rejects (measured on 904 signature shapes with eleven apt versions), a bad signature beside a good one, and a signature hashed with SHA-1. Key files are read as apt reads them.
- Strict mode covers flat repositories and waits up to 15 seconds for a signed adoption in progress before it refuses a `.deb`.
- Six 1.0.x log messages are replaced by snake_case events, and signature refusals have more exact reasons (`bad_signature`, `malformed_clearsign`, `malformed_signature`).
- Built with Go 1.27.5 or newer, with dependencies updated for every known advisory; `govulncheck` finds no vulnerability the code reaches.

### Fixed

- Garbage collection frees disk again on a busy cache: a pass that runs out of time no longer keeps the pass that deletes unused files from running, and a failing pass no longer stops the ones after it (issue #14, reported by @skibbipl).
- With adoption disabled, a repository no longer stays frozen at its first cached release (#18). Responses keep upstream's `Last-Modified` date, and content ETags answer conditional requests (#17).
- A request with a query string is served instead of answered 400, which stopped `do-release-upgrade` (#19, @santonoff; also in 1.0.6). Files that are neither an index nor a package, such as Ubuntu's release upgrader, installer images and signing keys, are checked with upstream each time they are served.
- `Release` and `Release.gpg` are served from the same snapshot as `InRelease`, so Debian installer mirror checks work (#30, @charlescurley).
- A temporary upstream 404 can no longer leave a new snapshot without its `Sources` indexes, or without a `Packages` index the suite already served (#29, @charlescurley; discussion #35).
- Repositories that serve odd index files adopt: a plain index answered with its compressed sibling (#32, @hraphael, Raspberry Pi; packages.icinga.com), a zero-byte `Packages.gz` (Caddy on Cloudsmith), gzip with trailing NUL padding (ClickHouse; PR #26 by @shyndman) and empty indexes answered with HTTP 204 (PR #22 by @lcaflc).
- `upstream.idle_read_timeout` is enforced: a silent upstream no longer holds a download, and the adoption behind it, for five minutes.
- Faster adoptions: `Packages.xz` and `Sources.xz` are no longer read one byte per system call, inserts use prepared statements (PR #28 by @shyndman), and idle SQLite read connections are kept between requests.
- Robustness: an `InRelease` the signature library cannot decode no longer crashes the daemon, a crafted signature packet can no longer make it allocate gigabytes, a backward clock step no longer freezes freshness checks, and panics in background work are recovered and logged.
- Upstream downloads are no longer decompressed in transit, an adoption stops a download at the size its `Release` declares, and restarting a partial download no longer uses up a retry.
- In strict mode, a `.deb` whose vouching snapshot is retired or replaced while it downloads is refused instead of served unchecked.
