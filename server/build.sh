#!/bin/bash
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

set -ex

TAG=${TAG:-latest}
GHCR_REPO=${GHCR_REPO:-}
BUILD_METADATA_FILE=${BUILD_METADATA_FILE:-build/server-image-metadata.json}
mkdir -p "$(dirname "${BUILD_METADATA_FILE}")"

docker buildx rm server-builder || true

docker buildx create --use --name server-builder

docker buildx inspect --bootstrap

docker buildx ls

IMAGE_TAGS=(-t opensandbox/server:${TAG} -t sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/server:${TAG})
LATEST_TAGS=()
if [[ -n "${GHCR_REPO}" ]]; then
  IMAGE_TAGS+=(-t "${GHCR_REPO}/server:${TAG}")
fi
if [[ "${TAG}" == v* ]]; then
  LATEST_TAGS+=(-t opensandbox/server:latest -t sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/server:latest)
  if [[ -n "${GHCR_REPO}" ]]; then
    LATEST_TAGS+=(-t "${GHCR_REPO}/server:latest")
  fi
fi

# Forward the release version into the build when set, so hatch-vcs resolves the
# real version instead of falling back to fallback_version (0.1.0.dev0) in the
# .git-less image build. The workflow sets this to the tag without the leading
# "v" (e.g. 0.2.2). Unset for local/non-release builds -> current behavior.
BUILD_ARGS=()
# IMAGE_REVISION (the release workflow sets it) records the source commit, so a
# reused image can prove which commit it was built from.
if [[ -n "${IMAGE_REVISION:-}" ]]; then
  BUILD_ARGS+=(--label "org.opencontainers.image.revision=${IMAGE_REVISION}")
fi
if [[ -n "${SETUPTOOLS_SCM_PRETEND_VERSION:-}" ]]; then
  BUILD_ARGS+=(--build-arg "SETUPTOOLS_SCM_PRETEND_VERSION=${SETUPTOOLS_SCM_PRETEND_VERSION}")
fi
if [[ -n "${APT_MIRROR:-}" ]]; then
  BUILD_ARGS+=(--build-arg "APT_MIRROR=${APT_MIRROR}")
fi

PUSH=${PUSH:-true}
if [ "$PUSH" == "true" ]; then
  PLATFORM="linux/amd64,linux/arm64"
  EXPORTER=(--push)
else
  # dry-run / local rehearsal: single-arch, load into the local docker
  PLATFORM="linux/amd64"
  EXPORTER=(--load)
fi

docker buildx build \
  "${IMAGE_TAGS[@]}" \
  "${LATEST_TAGS[@]}" \
  "${BUILD_ARGS[@]}" \
  --platform "${PLATFORM}" \
  --metadata-file "${BUILD_METADATA_FILE}" \
  "${EXPORTER[@]}" \
  .
