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

set -euo pipefail

if [[ $# -gt 1 || ( $# -eq 1 && ! -f "$1" ) ]]; then
    echo "Usage: $0 [/path/to/pinned/envd]" >&2
    exit 2
fi

dir=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/e2b-real-envd.XXXXXXXXXXXX")
work=$(cd "$work" && pwd)
context="$work/context"
image=$(basename "$work" | tr '[:upper:]' '[:lower:]')
cleanup() {
    if [[ -s "$work/cid" ]]; then
        docker rm -f "$(cat "$work/cid")" >/dev/null 2>&1 || true
    fi
    if [[ -f "$work/built" ]]; then
        docker image rm "$image" >/dev/null || echo "Could not remove $image" >&2
    fi
    rm -rf "$work"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

case "$(docker info --format '{{.Architecture}}')" in
    x86_64) arch=amd64 ;;
    aarch64) arch=arm64 ;;
    *) echo "Unsupported Docker architecture" >&2; exit 1 ;;
esac
mkdir "$context"
if [[ $# -eq 1 ]]; then
    cp "$1" "$context/envd"
else
    pin=f32ee8a2a50052f32e3632ceb451111a98dd5104
    git init -q "$work/runtime"
    (
        cd "$work/runtime"
        git fetch --depth=1 https://github.com/e2b-dev/runtime.git "$pin"
        git checkout -q --detach FETCH_HEAD
        test "$(git rev-parse HEAD)" = "$pin"
        cd packages/envd
        GOTOOLCHAIN=go1.26.11 GOWORK=off CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
            go build -mod=readonly -trimpath -buildvcs=false \
            -ldflags '-X=main.commitSHA=f32ee8a -s -w -buildid=' -o "$context/envd" .
    )
fi
(cd "$context" && sha256sum -c "$dir/envd.sha256")
echo "Test binary: linux/$arch, envd: linux/amd64"
cp "$dir"/{Dockerfile,check.py,requirements.txt} "$context/"
(
    cd "$dir"
    CGO_ENABLED=0 GOOS=linux GOARCH=$arch go test -c -trimpath -o "$context/loop.test" .
)
docker build --platform "linux/$arch" -t "$image" "$context"
touch "$work/built"
docker run --rm --cidfile "$work/cid" --pull never --platform "linux/$arch" \
    --network none --pids-limit 128 --memory 512m --security-opt no-new-privileges \
    --cap-drop ALL --cap-add SETUID --cap-add SETGID --cap-add DAC_OVERRIDE --cap-add CHOWN "$image"
