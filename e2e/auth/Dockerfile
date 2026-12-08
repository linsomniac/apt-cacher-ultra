# e2e/auth: real apt against repositories that want credentials
# ([[upstream_auth]], client_auth = "upstream") through apt-cacher-ultra's
# TLS-MITM proxy, in one container: nginx serves the upstream fixtures over
# https, the daemon runs beside it, and apt clients with their own state
# directories talk to it. e2e/auth/run.sh builds and runs one image per
# client image; e2e/auth/README.md describes the scenarios.
#
# Three stages:
#   build     the daemon, as released (no e2ehooks tag).
#   fixtures  build-fixtures.sh: the two repositories, a throwaway signing
#             key, a throwaway test CA with nginx's certificate, and
#             nginx's password file (ruling R-H2-1, as e2e/flat).
#   test      ${CLIENT_IMAGE} with nginx, curl and jq; the test CA joins
#             the system trust store, which the daemon (Go) and the
#             direct-apt control (apt's https method) read. Its docker-*
#             apt.conf files are removed, so apt behaves as on a host.
#
# Build context is the repo root:
#   docker build -f e2e/auth/Dockerfile --build-arg CLIENT_IMAGE=ubuntu:24.04 \
#       -t acu-e2e-auth:ubuntu-24.04 .
ARG CLIENT_IMAGE=ubuntu:24.04

FROM golang:1.27-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -p 2 -trimpath \
    -ldflags "-s -w -X main.Version=0.0.0-e2e-auth" \
    -o /out/apt-cacher-ultra ./cmd/apt-cacher-ultra

FROM debian:bookworm-slim AS fixtures
RUN apt-get -o Acquire::Retries=3 update && \
    apt-get -o Acquire::Retries=3 install -y --no-install-recommends \
        apt-utils dpkg-dev gnupg gzip openssl && \
    rm -rf /var/lib/apt/lists/*
COPY e2e/auth/build-fixtures.sh /usr/local/bin/build-fixtures.sh
RUN bash /usr/local/bin/build-fixtures.sh /fixtures

FROM ${CLIENT_IMAGE} AS test
ENV DEBIAN_FRONTEND=noninteractive
RUN rm -f /etc/apt/apt.conf.d/docker-* && \
    apt-get -o Acquire::Retries=3 update && \
    apt-get -o Acquire::Retries=3 install -y --no-install-recommends \
        nginx-light curl jq ca-certificates && \
    apt-get clean && \
    rm -rf /var/lib/apt/lists/* /etc/apt/sources.list /etc/apt/sources.list.d/* && \
    mkdir -p /run/acu-e2e /var/log/acu-e2e
COPY --from=build /out/apt-cacher-ultra /usr/local/bin/apt-cacher-ultra
COPY --from=fixtures /fixtures /fixtures
RUN cp /fixtures/tls/ca.crt /usr/local/share/ca-certificates/acu-e2e-upstream.crt && \
    update-ca-certificates
COPY e2e/auth/nginx.conf /etc/acu-e2e/nginx.conf
COPY e2e/auth/test.sh /usr/local/lib/acu-e2e/
CMD ["bash", "/usr/local/lib/acu-e2e/test.sh"]
