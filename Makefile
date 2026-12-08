.PHONY: build test test-race lint shellcheck check-deps check-deps-test fmt deb e2e e2e-flat e2e-auth e2e-live e2e-apt-oracle e2e-apt-oracle-old deb-test apt-repo-test clean

GO        ?= go
BIN       := apt-cacher-ultra
BUILD_DIR := build
VERSION   ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS   := -s -w -X main.Version=$(VERSION)

# Debian policy requires upstream_version to start with a digit, so a
# bare git short-hash like "cc679df" is rejected. Strip leading non-
# digit characters for the .deb build only; binary/main.Version still
# carries the full descriptor for diagnostics. If stripping leaves
# nothing (e.g. an all-hex-letters hash, or an untagged repo where
# `git describe` printed "dev"), fall back to "0".
DEB_VERSION := $(shell echo '$(VERSION)' | sed -E -e 's/^[^0-9]+//' -e 's/^$$/0/')

# Keep the distributed binary independent of the build host's libc/loader.
# Scope this to the build: the race-enabled test target needs cgo.
build:
	@mkdir -p $(BUILD_DIR)
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o $(BUILD_DIR)/$(BIN) ./cmd/apt-cacher-ultra

test:
	$(GO) test ./...

# CI's timeout (.github/workflows/ci.yaml and release.yaml run the same
# command; keep the three in step). -timeout is go test's own limit for each
# package's test binary, not a GitHub one. On a GitHub runner internal/cache
# and internal/freshness each take about 7.5 minutes under -race (453 s and
# 446 s on main, 2026-12-03), and more on a loaded machine, so 10m left too
# little room.
test-race:
	$(GO) test -race -timeout 20m ./...

# Package-level guard backing security/openpgp.vex.json. Check both production
# architectures even when the host only builds one of them.
check-deps:
	GO="$(GO)" bash scripts/check-no-legacy-openpgp.sh

check-deps-test:
	GO="$(GO)" bash scripts/test-check-no-legacy-openpgp.sh

# CI's lint job: golangci-lint, also over the e2ehooks build (e2e/flat's
# test seam, cmd/apt-cacher-ultra/e2ehooks.go, compiles only with that tag),
# and ShellCheck.
lint: shellcheck
	golangci-lint run ./...
	golangci-lint run --build-tags e2ehooks ./cmd/...

# ShellCheck over the e2e harnesses and the package's maintainer scripts,
# from its pinned image (needs docker): ShellCheck versions differ in what
# they flag (0.9.0, GitHub's ubuntu-latest, reports an SC2015 that 0.11.0
# does not), so CI's lint job and every checkout run this one version.
SHELLCHECK_IMAGE := koalaman/shellcheck:v0.11.0
SHELL_SCRIPTS    := e2e/flat/*.sh e2e/auth/*.sh e2e/live/*.sh e2e/apt-oracle/*.sh e2e/deb/*.sh packaging/scripts/*.sh scripts/smoke-test-docker.sh scripts/check-no-legacy-openpgp.sh scripts/test-check-no-legacy-openpgp.sh

shellcheck:
	docker run --rm -v "$(CURDIR):/mnt:ro" -w /mnt $(SHELLCHECK_IMAGE) -x $(SHELL_SCRIPTS)

fmt:
	gofmt -w .
	$(GO) mod tidy

deb: build
	VERSION=$(DEB_VERSION) nfpm pkg --packager deb --config packaging/nfpm.yaml --target $(BUILD_DIR)/

# SPEC §12.4 docker-compose end-to-end test: real apt against a mock
# upstream, through apt-cacher-ultra. Slower CI lane; needs a working
# `docker` + `docker compose`.
e2e:
	bash e2e/run.sh

# Spec §7 real-apt end-to-end test of flat repositories: nginx, the daemon
# and apt clients in one container per client image (e2e/flat/README.md).
# Default images: debian:11 ubuntu:22.04 ubuntu:24.04 debian:12 debian:13
# ubuntu:26.04, about 2.5 minutes each plus the build; debian:11 and
# ubuntu:26.04 also wait for the unsigned confirmation, which lands 5 to 15
# minutes after first contact (about 6 to 7 minutes each in all, about 14
# when a third retry is needed). Override with E2E_FLAT_IMAGES (and
# E2E_FLAT_UNSIGNED_IMAGES); give each checkout its own E2E_FLAT_NAME (the
# image and container name prefix) so concurrent runs do not collide.
e2e-flat:
	bash e2e/flat/run.sh

# Real apt against repositories that want credentials ([[upstream_auth]]),
# through the daemon's TLS-MITM proxy: nginx (https, Basic credentials),
# the daemon and apt clients in one container per client image
# (e2e/auth/README.md). No network beyond the image builds. Default images:
# ubuntu:24.04 debian:12 ubuntu:22.04, about 10 seconds each plus the
# build (about 3 minutes the first time, for the Go build).
# Override with E2E_AUTH_IMAGES; give each checkout its own E2E_AUTH_NAME
# (the image and container name prefix, default acu-e2e-auth) so
# concurrent runs do not collide.
e2e-auth:
	bash e2e/auth/run.sh

# The manual live-upstream smoke (e2e/live/README.md): a release-built
# daemon and real apt clients against pkgs.k8s.io, NVIDIA CUDA,
# libnvidia-container, pkg.jenkins.io and download.sublimetext.com, with
# adoption and strict mode on; about 5 minutes. It needs network access to
# those five vendors, so it is run by hand before 1.1.0 and before later
# releases that change the request path, adoption or vouching, never in CI.
# E2E_LIVE_NAME names its image and container (default acu-e2e-live); give
# each checkout its own E2E_LIVE_NAME so concurrent runs do not collide (a
# run removes a container of its name first, a running one too).
e2e-live:
	bash e2e/live/run.sh

# The manual apt oracle (e2e/apt-oracle/README.md): the real apt of the six
# client images, each in a container without network, on the verifier's
# signature-shape corpus (internal/gpg/testdata/aptshapes), compared with the
# verdicts recorded beside it; a difference is "apt changed" and fails.
# About 90 seconds on 12 cores with the images cached. Run by hand before
# every release, after `docker pull` of the eleven images (the README's
# "Running it" gives the loop: a cached tag is never refreshed, so without
# it the run measures the old images and passes by construction), after a
# go-crypto upgrade and after a change to internal/gpg's armor or
# signature checks, never in CI. E2E_APT_ORACLE_IMAGES picks some
# of the six; bash e2e/apt-oracle/run.sh --record re-records the verdicts.
# e2e-apt-oracle-old is the same for the five older client images
# (debian:10, ubuntu:20.04, 18.04, 16.04 and 14.04: verdicts-old.txt), about
# 100 seconds; the release gate runs both.
e2e-apt-oracle:
	bash e2e/apt-oracle/run.sh

e2e-apt-oracle-old:
	bash e2e/apt-oracle/run.sh --old

# SPEC §14 step 3 .deb install validation: build the .deb in a
# golang stage, then install on each Ubuntu LTS target and verify
# the package contract. Default matrix is 24.04 + 26.04; override
# with UBUNTU_VERSIONS for development.
deb-test:
	bash e2e/deb/run.sh

# Fast, docker-free unit tests for the apt-repo publishing scripts
# (scripts/select-stable-tags.sh, scripts/build-apt-repo.sh). The
# containerized signature/install gate lives in
# scripts/smoke-test-apt-repo.sh and runs in CI.
apt-repo-test:
	bash e2e/apt-repo/test.sh

clean:
	rm -rf $(BUILD_DIR)
