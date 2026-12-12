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

# Shared by the Git and registry integration tests. Run each with bash.
release_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
fixture="$(mktemp -d)"
registry_pid=""
cleanup() {
  if [[ -n "$registry_pid" ]]; then
    kill "$registry_pid" 2>/dev/null || true
    wait "$registry_pid" 2>/dev/null || true
  fi
  rm -rf "$fixture"
}
trap cleanup EXIT

mkdir -p "$fixture/work" "$fixture/tmp" "$fixture/home"
cd "$fixture/work"
export HOME="$fixture/home" TMPDIR="$fixture/tmp" GIT_CONFIG_NOSYSTEM=1
export GIT_CONFIG_GLOBAL=/dev/null
unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE EMERGENCY_BACKPORT_CVE
git init -q -b main
git config user.name "Release fixture"
git config user.email "fixture@example.invalid"

expect_failure() {
  local reason="$1"
  shift
  if "$@" >"$fixture/failure.log" 2>&1; then
    echo "Unexpected success: $*" >&2
    exit 1
  fi
  if ! grep -F -- "$reason" "$fixture/failure.log" >/dev/null; then
    cat "$fixture/failure.log" >&2
    echo "Expected failure containing: $reason" >&2
    exit 1
  fi
}
