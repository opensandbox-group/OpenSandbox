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

# All-in-one Ubuntu 24.04 development & testing image for OpenSandbox
# (including fast-sandbox, server, components/*, kubernetes, sdks/*, cli, console, docs)
# with built-in Docker-in-Docker (dockerd) startup support.

FROM ubuntu:24.04

ARG TARGETARCH

# Optional mirror/proxy overrides for restricted build networks (empty = upstream defaults)
ARG APT_MIRROR=
ARG DOCKER_APT_MIRROR=
ARG GOPROXY=https://proxy.golang.org,direct
ARG PIP_INDEX_URL=
ARG NPM_REGISTRY=

# Optional fast-sandbox source overrides (default: read from manifests/third-party/fast-sandbox.commit)
ARG FSB_REPO_OVERRIDE=
ARG FSB_COMMIT_OVERRIDE=
# Set to 0 to skip pre-downloading language/project dependencies (toolchain + source only)
ARG PREWARM_DEPS=1

# Pinned toolchain versions aligned with OpenSandbox & fast-sandbox CI
ARG GO_VERSION=1.26.11
ARG GOLANGCI_LINT_VERSION=v2.13.2
ARG CONTROLLER_GEN_VERSION=v0.20.1
ARG KUSTOMIZE_VERSION=v5.6.0
ARG ENVTEST_VERSION=release-0.22
ARG PROTOC_VERSION=29.3
ARG PROTOC_GEN_GO_VERSION=v1.36.11
ARG PROTOC_GEN_GO_GRPC_VERSION=v1.6.0
ARG NODE_MAJOR=22
ARG PNPM_VERSION=9.15.0
ARG DOTNET_CHANNEL=10.0
ARG KUBECTL_VERSION=v1.32.3
ARG HELM_VERSION=v3.21.3
ARG HELM_DOCS_VERSION=1.14.2
ARG KIND_VERSION=v0.31.0
ARG YQ_VERSION=v4.45.1

ENV DEBIAN_FRONTEND=noninteractive \
    LANG=C.UTF-8 \
    LC_ALL=C.UTF-8 \
    TZ=UTC \
    GOROOT=/usr/local/go \
    GOPATH=/root/go \
    GOMODCACHE=/opt/cache/go/mod \
    GOCACHE=/opt/cache/go/build \
    GO_TOOLS_BIN=/usr/local/go-tools/bin \
    JAVA_HOME=/usr/lib/jvm/default-java \
    GRADLE_USER_HOME=/opt/cache/gradle \
    DOTNET_ROOT=/usr/share/dotnet \
    DOTNET_CLI_TELEMETRY_OPTOUT=1 \
    NUGET_PACKAGES=/opt/cache/nuget \
    UV_PYTHON_INSTALL_DIR=/opt/uv/python \
    UV_TOOL_DIR=/opt/uv/tools \
    UV_TOOL_BIN_DIR=/usr/local/bin \
    UV_CACHE_DIR=/opt/cache/uv \
    UV_LINK_MODE=copy \
    PNPM_STORE_DIR=/opt/cache/pnpm-store \
    NPM_CONFIG_CACHE=/opt/cache/npm \
    KUBEBUILDER_ASSETS_DIR=/opt/cache/envtest \
    DOCKER_BUILDKIT=1

ENV PATH="/usr/local/go/bin:/usr/local/go-tools/bin:/root/go/bin:/usr/share/dotnet:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

SHELL ["/bin/bash", "-euo", "pipefail", "-c"]

# 1. Configure optional Ubuntu APT mirror and install base OS, C/C++/eBPF,
#    fast-sandbox filesystem/networking, and common dev/debug packages.
RUN if [ -n "${APT_MIRROR}" ]; then \
        for f in /etc/apt/sources.list /etc/apt/sources.list.d/ubuntu.sources; do \
            if [ -f "$f" ]; then \
                sed -i -E "s|https?://(archive|security|ports)\.ubuntu\.com|https://${APT_MIRROR}|g" "$f"; \
            fi; \
        done; \
    fi \
    && apt-get update \
    && apt-get install -y --no-install-recommends \
        # Core build & VCS tools
        ca-certificates \
        curl \
        wget \
        gnupg \
        lsb-release \
        apt-transport-https \
        software-properties-common \
        git \
        git-lfs \
        build-essential \
        gcc \
        g++ \
        make \
        cmake \
        pkg-config \
        autoconf \
        automake \
        libtool \
        patch \
        rsync \
        unzip \
        zip \
        xz-utils \
        tar \
        gzip \
        bzip2 \
        zstd \
        sudo \
        tini \
        openssh-client \
        # eBPF / CGO / kernel headers (execd-ebpf, race detector)
        clang \
        llvm \
        libbpf-dev \
        libelf-dev \
        elfutils \
        linux-libc-dev \
        # fast-sandbox / Firecracker / OverlayBD / egress / K8s runtime deps
        xfsprogs \
        e2fsprogs \
        squashfs-tools \
        fuse3 \
        iptables \
        nftables \
        iproute2 \
        iputils-ping \
        dnsutils \
        net-tools \
        netcat-openbsd \
        socat \
        tcpdump \
        openssl \
        kmod \
        udev \
        util-linux \
        mount \
        acl \
        # Python 3.12 system runtime & Java 17 (Kotlin/Gradle SDK)
        python3 \
        python3-pip \
        python3-venv \
        python3-dev \
        openjdk-17-jdk-headless \
        # .NET runtime native libs
        libicu74 \
        libssl3t64 \
        # Common dev & debug tools
        vim \
        nano \
        tmux \
        htop \
        lsof \
        strace \
        gdb \
        jq \
        ripgrep \
        fd-find \
        tree \
        less \
        file \
        procps \
        psmisc \
        bash-completion \
        zsh \
        fzf \
    && ln -sf /usr/bin/fdfind /usr/local/bin/fd \
    && git lfs install --system \
    && rm -rf /var/lib/apt/lists/*

# Resolve JAVA_HOME dynamically for arm64 vs amd64
RUN ARCH="${TARGETARCH:-$(dpkg --print-architecture)}" \
    && ln -sfn "/usr/lib/jvm/java-17-openjdk-${ARCH}" /usr/lib/jvm/default-java

# 2. Install Docker Engine (Docker-in-Docker: docker-ce, containerd, buildx, compose)
RUN ARCH="${TARGETARCH:-$(dpkg --print-architecture)}" \
    && install -m 0755 -d /etc/apt/keyrings \
    && DOCKER_REPO_URL="${DOCKER_APT_MIRROR:-https://download.docker.com/linux/ubuntu}" \
    && curl -fsSL "${DOCKER_REPO_URL}/gpg" | gpg --dearmor -o /etc/apt/keyrings/docker.gpg \
    && chmod a+r /etc/apt/keyrings/docker.gpg \
    && echo "deb [arch=${ARCH} signed-by=/etc/apt/keyrings/docker.gpg] ${DOCKER_REPO_URL} noble stable" \
        > /etc/apt/sources.list.d/docker.list \
    && apt-get update \
    && apt-get install -y --no-install-recommends \
        docker-ce \
        docker-ce-cli \
        containerd.io \
        docker-buildx-plugin \
        docker-compose-plugin \
    && rm -rf /var/lib/apt/lists/* \
    && mkdir -p /etc/docker \
    && cat <<'EOF' > /etc/docker/daemon.json
{
  "features": {
    "buildkit": true
  },
  "log-driver": "json-file",
  "log-opts": {
    "max-size": "50m",
    "max-file": "3"
  },
  "default-ulimits": {
    "nofile": {
      "Name": "nofile",
      "Soft": 65536,
      "Hard": 1048576
    }
  }
}
EOF

# 3. Install Go toolchain and OpenSandbox / fast-sandbox Go dev & codegen tools
RUN ARCH="${TARGETARCH:-$(dpkg --print-architecture)}" \
    && curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-${ARCH}.tar.gz" -o /tmp/go.tar.gz \
    && rm -rf /usr/local/go \
    && tar -C /usr/local -xzf /tmp/go.tar.gz \
    && rm -f /tmp/go.tar.gz \
    && go version

RUN mkdir -p "${GO_TOOLS_BIN}" \
    && GOPROXY="${GOPROXY}" GOBIN="${GO_TOOLS_BIN}" go install "github.com/golangci/golangci-lint/v2/cmd/golangci-lint@${GOLANGCI_LINT_VERSION}" \
    && GOPROXY="${GOPROXY}" GOBIN="${GO_TOOLS_BIN}" go install "sigs.k8s.io/controller-tools/cmd/controller-gen@${CONTROLLER_GEN_VERSION}" \
    && GOPROXY="${GOPROXY}" GOBIN="${GO_TOOLS_BIN}" go install "sigs.k8s.io/kustomize/kustomize/v5@${KUSTOMIZE_VERSION}" \
    && GOPROXY="${GOPROXY}" GOBIN="${GO_TOOLS_BIN}" go install "sigs.k8s.io/controller-runtime/tools/setup-envtest@${ENVTEST_VERSION}" \
    && GOPROXY="${GOPROXY}" GOBIN="${GO_TOOLS_BIN}" go install "google.golang.org/protobuf/cmd/protoc-gen-go@${PROTOC_GEN_GO_VERSION}" \
    && GOPROXY="${GOPROXY}" GOBIN="${GO_TOOLS_BIN}" go install "google.golang.org/grpc/cmd/protoc-gen-go-grpc@${PROTOC_GEN_GO_GRPC_VERSION}" \
    && GOPROXY="${GOPROXY}" GOBIN="${GO_TOOLS_BIN}" go install "github.com/go-delve/delve/cmd/dlv@latest" \
    && GOPROXY="${GOPROXY}" GOBIN="${GO_TOOLS_BIN}" go install "golang.org/x/tools/cmd/goimports@latest" \
    && GOPROXY="${GOPROXY}" GOBIN="${GO_TOOLS_BIN}" go install "github.com/onsi/ginkgo/v2/ginkgo@latest" \
    && GOPROXY="${GOPROXY}" GOBIN="${GO_TOOLS_BIN}" go install "github.com/google/go-containerregistry/cmd/crane@latest" \
    && GOPROXY="${GOPROXY}" GOBIN="${GO_TOOLS_BIN}" go install "oras.land/oras/cmd/oras@latest" \
    && go clean -cache -modcache \
    && rm -rf /root/.cache/go-build

# 4. Install protoc (pinned to match fast-sandbox Makefile)
RUN ARCH="${TARGETARCH:-$(dpkg --print-architecture)}" \
    && case "${ARCH}" in \
        amd64) PROTOC_ARCH="x86_64" ;; \
        arm64) PROTOC_ARCH="aarch_64" ;; \
        *) echo "Unsupported arch: ${ARCH}" >&2; exit 1 ;; \
    esac \
    && curl -fsSL "https://github.com/protocolbuffers/protobuf/releases/download/v${PROTOC_VERSION}/protoc-${PROTOC_VERSION}-linux-${PROTOC_ARCH}.zip" -o /tmp/protoc.zip \
    && unzip -q /tmp/protoc.zip -d /usr/local \
    && chmod 0755 /usr/local/bin/protoc \
    && rm -f /tmp/protoc.zip /usr/local/readme.txt \
    && protoc --version

# 5. Install uv, managed Python interpreters (3.10 / 3.11 / 3.12), and Python dev tools
RUN curl -LsSf https://astral.sh/uv/install.sh | env UV_INSTALL_DIR=/usr/local/bin sh \
    && uv --version \
    && uv python install 3.10 3.11 3.12 \
    && if [ -n "${PIP_INDEX_URL}" ]; then export UV_DEFAULT_INDEX="${PIP_INDEX_URL}"; fi \
    && uv tool install ruff \
    && uv tool install pyright \
    && uv tool install pytest \
    && uv tool install ipython \
    && uv cache clean

# 6. Install Node.js 22 LTS & pnpm 9.15.0 (JS/TS SDKs, console/web, docs VitePress)
RUN curl -fsSL "https://deb.nodesource.com/setup_${NODE_MAJOR}.x" | bash - \
    && apt-get install -y --no-install-recommends nodejs \
    && rm -rf /var/lib/apt/lists/* \
    && if [ -n "${NPM_REGISTRY}" ]; then npm config set registry "${NPM_REGISTRY}"; fi \
    && npm install -g "pnpm@${PNPM_VERSION}" \
    && npm cache clean --force \
    && node --version && pnpm --version

# 7. Install .NET 10 SDK (C# SDK & E2E tests)
RUN curl -fsSL https://dot.net/v1/dotnet-install.sh -o /tmp/dotnet-install.sh \
    && bash /tmp/dotnet-install.sh --channel "${DOTNET_CHANNEL}" --install-dir "${DOTNET_ROOT}" \
    && ln -sf "${DOTNET_ROOT}/dotnet" /usr/local/bin/dotnet \
    && rm -f /tmp/dotnet-install.sh \
    && dotnet --info

# 8. Install Kubernetes / Helm / kind / yq CLIs
RUN ARCH="${TARGETARCH:-$(dpkg --print-architecture)}" \
    && curl -fsSL "https://dl.k8s.io/release/${KUBECTL_VERSION}/bin/linux/${ARCH}/kubectl" -o /usr/local/bin/kubectl \
    && chmod 0755 /usr/local/bin/kubectl \
    && curl -fsSL "https://get.helm.sh/helm-${HELM_VERSION}-linux-${ARCH}.tar.gz" -o /tmp/helm.tar.gz \
    && tar -xzf /tmp/helm.tar.gz -C /tmp \
    && mv "/tmp/linux-${ARCH}/helm" /usr/local/bin/helm \
    && chmod 0755 /usr/local/bin/helm \
    && rm -rf /tmp/helm.tar.gz "/tmp/linux-${ARCH}" \
    && case "${ARCH}" in \
        amd64) HELM_DOCS_ARCH="x86_64" ;; \
        arm64) HELM_DOCS_ARCH="arm64" ;; \
        *) echo "Unsupported arch: ${ARCH}" >&2; exit 1 ;; \
    esac \
    && curl -fsSL "https://github.com/norwoodj/helm-docs/releases/download/v${HELM_DOCS_VERSION}/helm-docs_${HELM_DOCS_VERSION}_Linux_${HELM_DOCS_ARCH}.tar.gz" -o /tmp/helm-docs.tar.gz \
    && tar -xzf /tmp/helm-docs.tar.gz -C /tmp helm-docs \
    && mv /tmp/helm-docs /usr/local/bin/helm-docs \
    && chmod 0755 /usr/local/bin/helm-docs \
    && rm -f /tmp/helm-docs.tar.gz \
    && curl -fsSL "https://kind.sigs.k8s.io/dl/${KIND_VERSION}/kind-linux-${ARCH}" -o /usr/local/bin/kind \
    && chmod 0755 /usr/local/bin/kind \
    && curl -fsSL "https://github.com/mikefarah/yq/releases/download/${YQ_VERSION}/yq_linux_${ARCH}" -o /usr/local/bin/yq \
    && chmod 0755 /usr/local/bin/yq \
    && kubectl version --client \
    && helm version --short \
    && helm-docs --version \
    && kind version \
    && yq --version

COPY scripts/dev-image/entrypoint.sh /usr/local/bin/opensandbox-dev-entrypoint.sh
RUN chmod 0755 /usr/local/bin/opensandbox-dev-entrypoint.sh

# 9. Copy OpenSandbox repository source and materialize pinned fast-sandbox checkout
WORKDIR /workspace
COPY . /workspace

RUN git config --global --add safe.directory /workspace \
    && git config --global --add safe.directory /workspace/.fast-sandbox/src \
    && FSB_REPO="${FSB_REPO_OVERRIDE:-$(sed -n 's/^repo:[[:space:]]*//p' /workspace/manifests/third-party/fast-sandbox.commit)}" \
    && FSB_COMMIT="${FSB_COMMIT_OVERRIDE:-$(sed -n 's/^commit:[[:space:]]*//p' /workspace/manifests/third-party/fast-sandbox.commit)}" \
    && if [ -n "${FSB_REPO}" ] && [ -n "${FSB_COMMIT}" ]; then \
        mkdir -p /workspace/.fast-sandbox \
        && git clone --no-checkout "${FSB_REPO}" /workspace/.fast-sandbox/src \
        && git -C /workspace/.fast-sandbox/src checkout --detach "${FSB_COMMIT}"; \
    fi

# 10. Pre-warm project dependencies into /opt/cache/* and in-repo virtualenvs/node_modules
#     (caches stay warm under /opt/cache even when /workspace is bind-mounted at runtime)
RUN if [ "${PREWARM_DEPS}" = "1" ]; then \
        mkdir -p "${GOMODCACHE}" "${GOCACHE}" "${KUBEBUILDER_ASSETS_DIR}" \
        && export GOPROXY="${GOPROXY}" \
        && for mod_dir in \
            components/internal \
            components/execd \
            components/egress \
            components/ingress \
            components/e2b-shim \
            components/nodeagent \
            kubernetes \
            sdks/sandbox/go \
            tests/go \
            benchmark/tools \
            .fast-sandbox/src; do \
            if [ -f "/workspace/${mod_dir}/go.mod" ]; then \
                echo "==> go mod download: ${mod_dir}"; \
                (cd "/workspace/${mod_dir}" && go mod download); \
            fi; \
        done \
        && if [ -f /workspace/kubernetes/go.mod ]; then \
            K8S_ENVTEST_VER="$(cd /workspace/kubernetes && go list -m -f '{{ .Version }}' k8s.io/api | awk -F'[v.]' '{printf "1.%d", $3}')"; \
            echo "==> setup-envtest use ${K8S_ENVTEST_VER}"; \
            setup-envtest use "${K8S_ENVTEST_VER}" --bin-dir "${KUBEBUILDER_ASSETS_DIR}" -p path; \
        fi; \
    fi

RUN if [ "${PREWARM_DEPS}" = "1" ]; then \
        mkdir -p "${UV_CACHE_DIR}" /opt/venvs \
        && if [ -n "${PIP_INDEX_URL}" ]; then export UV_DEFAULT_INDEX="${PIP_INDEX_URL}"; fi \
        && for py_dir in \
            server \
            cli \
            sdks/sandbox/python \
            sdks/code-interpreter/python \
            sdks/mcp/sandbox/python \
            tests/python \
            .fast-sandbox/src/sdk/python; do \
            if [ -f "/workspace/${py_dir}/pyproject.toml" ]; then \
                echo "==> uv sync: ${py_dir}"; \
                if [ -f "/workspace/${py_dir}/uv.lock" ]; then \
                    (cd "/workspace/${py_dir}" && uv sync --frozen); \
                else \
                    (cd "/workspace/${py_dir}" && uv sync); \
                fi; \
            fi; \
        done \
        && if [ -f /workspace/console/bff/requirements.txt ]; then \
            echo "==> uv pip install: console/bff"; \
            uv venv --python 3.12 /opt/venvs/console-bff \
            && uv pip install --python /opt/venvs/console-bff/bin/python -r /workspace/console/bff/requirements.txt; \
        fi \
        && if [ -f /workspace/components/egress/requirements-mitmproxy.txt ]; then \
            echo "==> uv pip install: components/egress mitmproxy"; \
            uv venv --python 3.11 /opt/venvs/egress-mitmproxy \
            && uv pip install --python /opt/venvs/egress-mitmproxy/bin/python -r /workspace/components/egress/requirements-mitmproxy.txt; \
        fi; \
    fi

RUN if [ "${PREWARM_DEPS}" = "1" ]; then \
        mkdir -p "${PNPM_STORE_DIR}" "${NPM_CONFIG_CACHE}" \
        && if [ -n "${NPM_REGISTRY}" ]; then \
            pnpm config set registry "${NPM_REGISTRY}" \
            && npm config set registry "${NPM_REGISTRY}"; \
        fi \
        && pnpm config set store-dir "${PNPM_STORE_DIR}" \
        && for js_dir in sdks console/web docs tests/javascript; do \
            if [ -f "/workspace/${js_dir}/package.json" ]; then \
                if [ -f "/workspace/${js_dir}/pnpm-lock.yaml" ]; then \
                    echo "==> pnpm install: ${js_dir}"; \
                    (cd "/workspace/${js_dir}" && pnpm install --frozen-lockfile); \
                elif [ -f "/workspace/${js_dir}/package-lock.json" ]; then \
                    echo "==> npm ci: ${js_dir}"; \
                    (cd "/workspace/${js_dir}" && npm ci); \
                else \
                    echo "==> pnpm install (no lockfile): ${js_dir}"; \
                    (cd "/workspace/${js_dir}" && pnpm install); \
                fi; \
            fi; \
        done; \
    fi

RUN if [ "${PREWARM_DEPS}" = "1" ]; then \
        mkdir -p "${GRADLE_USER_HOME}" "${NUGET_PACKAGES}" \
        && if [ -x "/workspace/sdks/sandbox/kotlin/gradlew" ]; then \
            echo "==> gradlew dependencies: sdks/sandbox/kotlin"; \
            (cd "/workspace/sdks/sandbox/kotlin" && ./gradlew --no-daemon \
                :sandbox:dependencies \
                :sandbox-api:dependencies \
                :sandbox-pool-redis:dependencies \
                :code-interpreter:dependencies >/dev/null); \
        fi \
        && for cs_target in \
            sdks/sandbox/csharp/OpenSandbox.sln \
            sdks/code-interpreter/csharp/OpenSandbox.CodeInterpreter.sln \
            tests/csharp/OpenSandbox.E2ETests/OpenSandbox.E2ETests.csproj; do \
            if [ -f "/workspace/${cs_target}" ]; then \
                echo "==> dotnet restore: ${cs_target}"; \
                dotnet restore "/workspace/${cs_target}"; \
            fi; \
        done; \
    fi

# Keep /var/lib/docker off the container's overlayfs root so nested overlay2 works
VOLUME ["/var/lib/docker"]

ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/opensandbox-dev-entrypoint.sh"]
CMD ["/bin/bash"]
