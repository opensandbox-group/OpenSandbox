#!/usr/bin/env bash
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

# Build script for the OpenSandbox Ubuntu 24.04 development & testing image.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"

IMAGE_NAME="${IMAGE_NAME:-opensandbox/dev-studio}"
DEFAULT_TAG="$(git -C "${REPO_ROOT}" rev-parse --short HEAD 2>/dev/null || echo "unknown")"
IMAGE_TAG="${IMAGE_TAG:-${DEFAULT_TAG}}"
FULL_IMAGE=""
PLATFORM="${PLATFORM:-linux/amd64}"
PUSH=0
NO_CACHE=0
PREWARM_DEPS="${PREWARM_DEPS:-1}"
APT_MIRROR="${APT_MIRROR:-}"
DOCKER_APT_MIRROR="${DOCKER_APT_MIRROR:-}"
GOPROXY="${GOPROXY:-}"
PIP_INDEX_URL="${PIP_INDEX_URL:-}"
NPM_REGISTRY="${NPM_REGISTRY:-}"
EXTRA_BUILD_ARGS=()

usage() {
    cat <<'EOF'
Usage: scripts/dev-image/build.sh [OPTIONS]

Build the Ubuntu 24.04 all-in-one development & testing Docker image for
OpenSandbox (including fast-sandbox) with built-in Docker-in-Docker support.

Options:
  -t, --tag <image[:tag]>      Target image reference (default: opensandbox/dev-studio:<git-short-sha>)
  --platform <platform>        Target platform(s) (default: linux/amd64)
  --push                       Push image to the registry in --tag after building (off by default)
  --no-cache                   Disable Docker build cache
  --no-prewarm                 Skip pre-downloading project dependencies (toolchain + source only)
  --apt-mirror <host>          Ubuntu APT mirror host (e.g. mirrors.aliyun.com)
  --docker-apt-mirror <url>    Docker CE APT repo URL (e.g. https://mirrors.aliyun.com/docker-ce/linux/ubuntu)
  --goproxy <url>              Go module proxy (e.g. https://goproxy.cn,direct)
  --pip-index-url <url>        Python/uv package index URL (e.g. https://mirrors.aliyun.com/pypi/simple)
  --npm-registry <url>         npm/pnpm registry URL (e.g. https://registry.npmmirror.com)
  --build-arg <KEY=VAL>        Pass an extra --build-arg to docker build (repeatable)
  -h, --help                   Show this help message

Environment variables:
  IMAGE_NAME, IMAGE_TAG, PLATFORM, APT_MIRROR, DOCKER_APT_MIRROR,
  GOPROXY, PIP_INDEX_URL, NPM_REGISTRY, HTTP_PROXY, HTTPS_PROXY, NO_PROXY

Examples:
  ./scripts/dev-image/build.sh
  ./scripts/dev-image/build.sh -t registry.example.com/opensandbox/dev-studio:latest --push
  ./scripts/dev-image/build.sh \
    --apt-mirror mirrors.aliyun.com \
    --docker-apt-mirror https://mirrors.aliyun.com/docker-ce/linux/ubuntu \
    --goproxy https://goproxy.cn,direct \
    --pip-index-url https://mirrors.aliyun.com/pypi/simple \
    --npm-registry https://registry.npmmirror.com
EOF
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        -t|--tag)
            [[ $# -ge 2 ]] || { echo "ERROR: $1 requires a value" >&2; exit 2; }
            FULL_IMAGE="$2"
            shift 2
            ;;
        --platform)
            [[ $# -ge 2 ]] || { echo "ERROR: $1 requires a value" >&2; exit 2; }
            PLATFORM="$2"
            shift 2
            ;;
        --push)
            PUSH=1
            shift
            ;;
        --no-cache)
            NO_CACHE=1
            shift
            ;;
        --no-prewarm)
            PREWARM_DEPS=0
            shift
            ;;
        --apt-mirror)
            [[ $# -ge 2 ]] || { echo "ERROR: $1 requires a value" >&2; exit 2; }
            APT_MIRROR="$2"
            shift 2
            ;;
        --docker-apt-mirror)
            [[ $# -ge 2 ]] || { echo "ERROR: $1 requires a value" >&2; exit 2; }
            DOCKER_APT_MIRROR="$2"
            shift 2
            ;;
        --goproxy)
            [[ $# -ge 2 ]] || { echo "ERROR: $1 requires a value" >&2; exit 2; }
            GOPROXY="$2"
            shift 2
            ;;
        --pip-index-url)
            [[ $# -ge 2 ]] || { echo "ERROR: $1 requires a value" >&2; exit 2; }
            PIP_INDEX_URL="$2"
            shift 2
            ;;
        --npm-registry)
            [[ $# -ge 2 ]] || { echo "ERROR: $1 requires a value" >&2; exit 2; }
            NPM_REGISTRY="$2"
            shift 2
            ;;
        --build-arg)
            [[ $# -ge 2 ]] || { echo "ERROR: $1 requires a value" >&2; exit 2; }
            EXTRA_BUILD_ARGS+=("--build-arg" "$2")
            shift 2
            ;;
        -h|--help)
            usage
            exit 0
            ;;
        *)
            echo "ERROR: unknown option: $1" >&2
            usage >&2
            exit 2
            ;;
    esac
done

if [[ -z "${FULL_IMAGE}" ]]; then
    FULL_IMAGE="${IMAGE_NAME}:${IMAGE_TAG}"
fi

if ! command -v docker >/dev/null 2>&1; then
    echo "ERROR: docker CLI not found on PATH" >&2
    exit 1
fi

BUILD_ARGS=("--build-arg" "PREWARM_DEPS=${PREWARM_DEPS}")
[[ -n "${APT_MIRROR}" ]] && BUILD_ARGS+=("--build-arg" "APT_MIRROR=${APT_MIRROR}")
[[ -n "${DOCKER_APT_MIRROR}" ]] && BUILD_ARGS+=("--build-arg" "DOCKER_APT_MIRROR=${DOCKER_APT_MIRROR}")
[[ -n "${GOPROXY}" ]] && BUILD_ARGS+=("--build-arg" "GOPROXY=${GOPROXY}")
[[ -n "${PIP_INDEX_URL}" ]] && BUILD_ARGS+=("--build-arg" "PIP_INDEX_URL=${PIP_INDEX_URL}")
[[ -n "${NPM_REGISTRY}" ]] && BUILD_ARGS+=("--build-arg" "NPM_REGISTRY=${NPM_REGISTRY}")

# Forward host HTTP/HTTPS proxy settings when present
for proxy_var in HTTP_PROXY HTTPS_PROXY NO_PROXY http_proxy https_proxy no_proxy; do
    if [[ -n "${!proxy_var:-}" ]]; then
        BUILD_ARGS+=("--build-arg" "${proxy_var}=${!proxy_var}")
    fi
done

if [[ ${#EXTRA_BUILD_ARGS[@]} -gt 0 ]]; then
    BUILD_ARGS+=("${EXTRA_BUILD_ARGS[@]}")
fi

DOCKER_FLAGS=()
[[ "${NO_CACHE}" == "1" ]] && DOCKER_FLAGS+=("--no-cache")
[[ -n "${PLATFORM}" ]] && DOCKER_FLAGS+=("--platform" "${PLATFORM}")

export DOCKER_BUILDKIT=1

echo "==> Building OpenSandbox dev image: ${FULL_IMAGE}"
echo "    Context  : ${REPO_ROOT}"
echo "    Prewarm  : ${PREWARM_DEPS}"
[[ -n "${PLATFORM}" ]] && echo "    Platform : ${PLATFORM}"
[[ -n "${APT_MIRROR}" ]] && echo "    APT      : ${APT_MIRROR}"
[[ -n "${GOPROXY}" ]] && echo "    GOPROXY  : ${GOPROXY}"

if [[ "${PLATFORM}" == *","* ]]; then
    # Multi-platform builds require buildx
    BUILDX_ARGS=("${DOCKER_FLAGS[@]}" "${BUILD_ARGS[@]}" -t "${FULL_IMAGE}" -f "${SCRIPT_DIR}/Dockerfile")
    if [[ "${PUSH}" == "1" ]]; then
        BUILDX_ARGS+=("--push")
    fi
    docker buildx build "${BUILDX_ARGS[@]}" "${REPO_ROOT}"
else
    docker build \
        "${DOCKER_FLAGS[@]}" \
        "${BUILD_ARGS[@]}" \
        -t "${FULL_IMAGE}" \
        -f "${SCRIPT_DIR}/Dockerfile" \
        "${REPO_ROOT}"

    if [[ "${PUSH}" == "1" ]]; then
        echo "==> Pushing ${FULL_IMAGE}"
        docker push "${FULL_IMAGE}"
    fi
fi

cat <<EOF

==> Build complete: ${FULL_IMAGE}

Quick start (using baked-in /workspace source + pre-warmed deps + built-in DinD):
  docker run --rm -it --privileged \\
    -v opensandbox-dev-docker:/var/lib/docker \\
    ${FULL_IMAGE}

Quick start (mounting your local checkout while keeping /opt/cache/* warm):
  docker run --rm -it --privileged \\
    -v "\$(pwd):/workspace" \\
    -v opensandbox-dev-docker:/var/lib/docker \\
    ${FULL_IMAGE}

For fast-sandbox / KVM / kind integration tests (Linux KVM host):
  docker run --rm -it --privileged \\
    --device /dev/kvm:/dev/kvm \\
    -v opensandbox-dev-docker:/var/lib/docker \\
    -v /lib/modules:/lib/modules:ro \\
    ${FULL_IMAGE}
EOF
