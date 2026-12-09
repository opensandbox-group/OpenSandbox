# Copyright 2026 The OpenSandbox Authors
# 
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
# 
#     http://www.apache.org/licenses/LICENSE-2.0
# 
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

FROM golang:1.26.11-bookworm AS builder

WORKDIR /workspace

ARG VERSION=dev
ARG GIT_COMMIT=unknown
ARG BUILD_TIME=unknown
ARG GOFLAGS=
ARG LDFLAGS=
ARG CGO_ENABLED=0
ARG CC=
ARG CXX=
ARG CFLAGS=
ARG CXXFLAGS=
ARG CGO_CFLAGS=
ARG CGO_CXXFLAGS=
ARG CGO_LDFLAGS=
# Optional module proxy for restricted build networks; empty keeps Go's
# environment (proxy.golang.org) untouched.
ARG GOPROXY=

# Copy only go mod/sum first for better caching
COPY components/egress/go.mod components/egress/go.sum ./components/egress/
# Bring internal module so replace ../internal works during download/build
COPY components/internal ./components/internal

WORKDIR /workspace/components/egress

# Static-ish build (no cgo by default) to simplify runtime deps.
RUN test -z "${GOPROXY}" || go env -w GOPROXY="${GOPROXY}" && go mod download

# Pre-download internal-module deps for the supervisor build below.
RUN cd /workspace/components/internal && go mod download

# Copy the rest of the egress sources
COPY components/egress ./
RUN if [ -n "${CC}" ]; then export CC; fi; \
    if [ -n "${CXX}" ]; then export CXX; fi; \
    export CGO_ENABLED="${CGO_ENABLED}" \
           CGO_CFLAGS="${CGO_CFLAGS:-${CFLAGS}}" \
           CGO_CXXFLAGS="${CGO_CXXFLAGS:-${CXXFLAGS}}" \
           CGO_LDFLAGS="${CGO_LDFLAGS}"; \
    go build ${GOFLAGS} -trimpath -buildvcs=false \
    -ldflags "${LDFLAGS} -buildid= -B none \
              -X 'github.com/alibaba/opensandbox/internal/version.Version=${VERSION}' \
              -X 'github.com/alibaba/opensandbox/internal/version.BuildTime=${BUILD_TIME}' \
              -X 'github.com/alibaba/opensandbox/internal/version.GitCommit=${GIT_COMMIT}'" \
    -o /out/egress .

# Build the opensandbox-supervisor binary from the internal module.
# Installed alongside /egress so a future ENTRYPOINT switch can wrap egress
# without changing this stage again.
RUN cd /workspace/components/internal && \
    if [ -n "${CC}" ]; then export CC; fi; \
    if [ -n "${CXX}" ]; then export CXX; fi; \
    export CGO_ENABLED="${CGO_ENABLED}" \
           CGO_CFLAGS="${CGO_CFLAGS:-${CFLAGS}}" \
           CGO_CXXFLAGS="${CGO_CXXFLAGS:-${CXXFLAGS}}" \
           CGO_LDFLAGS="${CGO_LDFLAGS}"; \
    go build ${GOFLAGS} -trimpath -buildvcs=false \
    -ldflags "${LDFLAGS} -buildid= -B none \
              -X 'github.com/alibaba/opensandbox/internal/version.Version=${VERSION}' \
              -X 'github.com/alibaba/opensandbox/internal/version.BuildTime=${BUILD_TIME}' \
              -X 'github.com/alibaba/opensandbox/internal/version.GitCommit=${GIT_COMMIT}'" \
    -o /out/opensandbox-supervisor ./cmd/supervisor

# egress-trace: read-only admission viewer (policy API + nft sets/leases +
# /proc sockets) for demos and troubleshooting; stdlib-only, same module.
# Run inside the container via docker exec.
RUN go build ${GOFLAGS} -trimpath -buildvcs=false \
    -ldflags "-s -w -buildid= -B none" \
    -o /out/egress-trace ./tools/egress-trace

FROM debian:bookworm-slim

# Optional Debian mirror host for restricted build networks (e.g.
# mirrors.aliyun.com); empty keeps the default deb.debian.org sources.
ARG APT_MIRROR=

# iptables is needed for DNS REDIRECT; ca-certificates for TLS to upstream resolvers
RUN if [ -n "${APT_MIRROR}" ]; then \
        set --; \
        for source in /etc/apt/sources.list /etc/apt/sources.list.d/*.sources; do \
            if [ -f "$source" ]; then set -- "$@" "$source"; fi; \
        done; \
        if [ "$#" -eq 0 ]; then \
            echo "APT_MIRROR requires a supported APT source file" >&2; exit 1; \
        fi; \
        sed -i "s|deb.debian.org|${APT_MIRROR}|g; s|security.debian.org|${APT_MIRROR}|g" \
            "$@"; \
    fi \
    && apt-get update \
    && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
        iptables \
        iproute2 \
        nftables \
        ca-certificates \
        sudo \
        curl \
        wget \
        net-tools \
        dnsutils \
        netcat-openbsd \
        iputils-ping \
        traceroute \
        telnet \
        tcpdump \
        nmap \
        htop \
        procps \
        strace \
        lsof \
        python3 \
        python3-pip \
    && rm -rf /var/lib/apt/lists/*

# Python mitmproxy (transparent mode): mitmdump runs as user mitmproxy; iptables skips this uid.
# /var/lib/mitmproxy is mitm's home, used as the confdir (CA + config.yaml live under .mitmproxy/).
# Optional PyPI index for restricted build networks (e.g.
# https://mirrors.aliyun.com/pypi/simple/); empty keeps the default index.
ARG PIP_INDEX_URL=
COPY components/egress/requirements-mitmproxy.txt /tmp/requirements-mitmproxy.txt
RUN useradd -r -u 10042 -d /var/lib/mitmproxy -s /usr/sbin/nologin mitmproxy \
    && mkdir -p /var/lib/mitmproxy/.mitmproxy \
    && chown -R mitmproxy:mitmproxy /var/lib/mitmproxy \
    && PIP_INDEX_URL="${PIP_INDEX_URL}" pip3 install --no-cache-dir --break-system-packages \
        -r /tmp/requirements-mitmproxy.txt \
    && (command -v mitmdump && mitmdump --version) \
    && mkdir -p /var/egress/mitmscripts

# Vendored mitmproxy patches (see mitmproxy/patches/README.md). Each patch is
# a std unified diff applied with -p1 against the installed mitmproxy package
# directory; a failed application must fail the build so an upstream upgrade
# can never silently drop a fix.
COPY components/egress/mitmproxy/patches /tmp/mitmproxy-patches
RUN set -eux; \
    apt-get update; \
    DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends patch; \
    rm -rf /var/lib/apt/lists/*; \
    MITMPROXY_PKG_DIR="$(python3 -c 'import mitmproxy, os; print(os.path.dirname(mitmproxy.__file__))')"; \
    for patch_file in /tmp/mitmproxy-patches/*.patch; do \
        echo "applying $(basename "$patch_file")"; \
        patch --forward -d "$MITMPROXY_PKG_DIR" -p1 < "$patch_file"; \
    done

# Static mitmproxy options (mode, listen_host, connection_strategy, stream_large_bodies,
# http2, ignore_hosts, ssl_verify_upstream_trusted_confdir). mitmdump auto-loads
# config.yaml from its confdir. Dynamic per-deployment options stay env-driven and
# are applied as --set by launch.go (which overrides values declared here).
COPY components/egress/mitmproxy/config.yaml /var/lib/mitmproxy/.mitmproxy/config.yaml
RUN chown mitmproxy:mitmproxy /var/lib/mitmproxy/.mitmproxy/config.yaml \
    && chmod 0644 /var/lib/mitmproxy/.mitmproxy/config.yaml

# All egress runtime artifacts live under one directory to keep paths grouped.
COPY --from=builder /out/egress /opt/opensandbox-egress/egress
COPY components/egress/third_party /opt/opensandbox-egress/licenses
COPY --from=builder /out/opensandbox-supervisor /opt/opensandbox-egress/supervisor
COPY --from=builder /out/egress-trace /opt/opensandbox-egress/egress-trace
# Pre-start hook: reap any mitmdump left over from a previous crashed
# egress, and remove stale DNS-redirect iptables rules + opensandbox_dns_redirect
# nft tables left pointing at a dead proxy. The `inet opensandbox` policy table
# is intentionally NOT touched — the nftables manager prepends its own delete
# and recreates the table on every ApplyStatic, so it is idempotent.
COPY components/egress/scripts/cleanup.sh /opt/opensandbox-egress/cleanup.sh
RUN chmod 0755 /opt/opensandbox-egress/cleanup.sh \
            /opt/opensandbox-egress/egress \
            /opt/opensandbox-egress/supervisor \
            /opt/opensandbox-egress/egress-trace \
    && ln -s /opt/opensandbox-egress/egress /egress \
    && ln -s /opt/opensandbox-egress/egress-trace /usr/local/bin/egress-trace

COPY components/egress/mitmscripts /var/egress/mitmscripts
# The mitmdump addon is loaded by the mitmproxy user (uid 10042): normalize
# permissions so a restrictive build umask (e.g. 027) can never leave the
# scripts unreadable to it. Check the installed libraries against the same
# interpreter and exact-version gate used by the H2 adapter before producing
# the image.
RUN chmod -R a+rX /var/egress/mitmscripts \
    && PYTHONPATH=/var/egress/mitmscripts python3 -c \
        'import sys; from credential_bound_h2 import PINS, dependency_versions_supported; \
         raise SystemExit(0 if dependency_versions_supported() else f"unsupported H2 runtime: interpreter={sys.implementation.name}, sys.version={sys.version!r}; required CPython 3.10/3.11 and packages={PINS}")'

# Supervisor wraps the egress binary: restarts on crash with backoff and
# forwards SIGTERM gracefully. The cleanup hook runs only as pre-start; the
# next egress process re-installs all redirect rules itself after startup,
# so there is nothing to run on post-exit.
# Expects OPENSANDBOX_NETWORK_POLICY env at runtime.
ENTRYPOINT ["/opt/opensandbox-egress/supervisor", \
            "--pre-start=/opt/opensandbox-egress/cleanup.sh", \
            "--name=egress", \
            "--grace-period=20s", \
            "--", \
            "/opt/opensandbox-egress/egress"]
