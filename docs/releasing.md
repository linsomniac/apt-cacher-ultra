# Releasing apt-cacher-ultra

The steps for every release, on the commit you tag. The release workflow
(`.github/workflows/release.yaml`) builds and publishes from the tag and
runs `go test -race ./...` and the test-seam check; it runs none of the
manual checks below, so they gate the tag. A failing step blocks the tag
until its README's procedure says what to do.

1. **CI is green on the commit.** `ci.yaml` runs on pushes to `main` and on
   pull requests: `go vet`, `go test -race`, golangci-lint (twice),
   `make shellcheck`, the e2e suite, e2e/deb, the `e2e-flat` matrix, the
   `e2e-auth` matrix and `make apt-repo-test`. A tag on another branch (a
   hotfix) gets none of them from the release workflow: run them, or push
   the branch through a pull request first.
2. **Pull the client images.** `docker run` never refreshes a cached tag, so
   a run without the pull measures the old images again and passes by
   construction. The eleven images and the loop are in
   [e2e/apt-oracle/README.md](../e2e/apt-oracle/README.md), *Running it*.
3. **The apt oracles:** `make e2e-apt-oracle` (the six current client
   images) and `make e2e-apt-oracle-old` (the five older ones). Each must
   pass: the images' apt still gives the verdicts and error classes the
   corpus records. A difference blocks the release until it is recorded
   and the table test agrees (the README's *When apt changes*). Add the
   runs' row to its *Results*.
4. **`make e2e-live`**, for a release that changes the request path,
   adoption or vouching (and before 1.1.0): the live-upstream smoke against
   five real vendors ([e2e/live/README.md](../e2e/live/README.md)). Add its
   row to that file's *Results*.
5. **The package-list model, long form,** for a release that changes
   anything that writes, names or deletes a suite's package list (the
   adoption commit, reconcile, the quarantine, suite removal, GC's sub-job
   D, a migration of those tables):
   `ACU_MODEL_SEEDS=40 ACU_MODEL_STEPS=300 go test ./internal/cache/ -run TestPackageLists_AModelOfTheSwitch -count=1`
   (about 85 seconds). The suite runs it at 12 seeds of 150 steps; this is
   the plan's full run, kept out of every `go test` for its time under
   `-race`. A failure names its seed: `ACU_MODEL_SEED=<n>` repeats it.
6. **The vendor anchors.** `go test ./internal/gpg` (step 1) verifies the
   committed vendor fixtures (`internal/gpg/testdata/vendors`) and pins each
   one's strong signer. The wider vendor survey the GC and upstream
   hardening plan re-ran at every verifier change uses anchors kept outside
   the tree, so it is not a release step; re-survey real vendors after a
   go-crypto upgrade or a verifier change, as that plan did.
7. **The release notes** (`docs/release-notes/<version>.md`), brought up to
   date with [Changelog.md](../Changelog.md) and committed before the tag.
   Their links name the tag being released (`/blob/1.1.0-rc1/` for that
   candidate): never `main`, which moves, and never
   links relative to the file (`../configuration.md`), which do not
   resolve in a GitHub release. The workflow uses the file as the
   release's body, where a line break inside a paragraph shows as a line
   break: write each paragraph and each list item on one line. Keep the
   file short (highlights, what to do before upgrading, the changes);
   detail that would make it long goes in a second file it links to, as
   `docs/release-notes/1.1.0-full.md` is for 1.1.0. A candidate may have
   concise notes in `docs/release-notes/1.1.0-rc1.md` linking to the
   cycle's full notes; update that file's tag links too.
   During an RC cycle, keep adding changes to the unreleased section of
   the changelog and to the cycle's full notes, so the final notes
   include changes from every candidate. Keep published candidates' notes
   as records of those releases. Before the final tag, roll up the full
   cycle into one changelog section for the release, write the short
   notes, and update the tag links to the final tag (`/blob/1.1.0/`).
8. **Tag** the commit (`MAJOR.MINOR.PATCH`, or `-rcN`; no `v` prefix) and
   check the release workflow's `Verify no e2e test seam` step on the tag.
   The workflow creates the GitHub release with the matching version's
   notes file, when present, followed by generated notes. A prerelease
   tag is marked as a prerelease and explicitly kept off GitHub's latest
   release. Its `.deb` uses `~rcN` internally, so the final version sorts
   newer; the download filename uses `-rcN` because GitHub rewrites `~`
   in asset names. `SHA256SUMS` must name the files as downloaded.
9. **Verify the published release:** the intended notes, binary, `.deb`,
   source archive and checksums are present; the binary reports the tag;
   and the package has the expected version. For a candidate, confirm
   the previous stable release remains latest and `Publish apt repo`'s
   publish job is skipped. RCs must not rebuild or deploy the apt
   repository. Docker's `latest` and stable minor tags are also left
   unchanged; the candidate gets its own version tag.

Why each check exists: `docs/open-decisions.md`, *Decided*: "The apt
oracle runs before every release, both sets of images" and "`make
e2e-live` runs before 1.1.0, and before later releases that change the
request path, adoption or vouching".
