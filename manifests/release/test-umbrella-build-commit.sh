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

# Checks create-umbrella-release.sh --build-commit (issue #3429): the BOM may
# only pair image digests with the commit they were built from.

set -euo pipefail

source_script="$(cd "$(dirname "$0")" && pwd)/create-umbrella-release.sh"
work="$(mktemp -d)"
# The script works on the repository it lives in, so run a copy in a scratch repo.
script="$work/manifests/release/create-umbrella-release.sh"
trap 'rm -rf "$work"' EXIT
failures=0

run() {
  # Prints the script's output and then its exit status; the guard runs before
  # anything that needs a full checkout.
  local status=0
  "$script" --version 9.9.9 --release-branch main --skip-remote-check --dry-run "$@" 2>&1 || status=$?
  echo "[exit ${status}]"
}

# A refused build commit must stop the script with an error, not warn and go
# on: a dry run in this scratch repo fails later anyway, so the exit status
# alone would not tell the two apart.
refused() {
  local name="$1" pattern="$2" out="$3"
  if grep -q -- "^\[umbrella\]\[error\] .*${pattern}" <<<"$out" && ! grep -q '^\[exit 0\]$' <<<"$out"; then
    echo "ok   - $name stops with an error"
  else
    echo "FAIL - $name (expected '$pattern' as an error that stops the script)"
    failures=$((failures + 1))
  fi
}

expect() {
  local name="$1" pattern="$2" want="$3" out="$4"
  if grep -q -- "$pattern" <<<"$out"; then got=present; else got=absent; fi
  if [[ "$got" == "$want" ]]; then
    echo "ok   - $name"
  else
    echo "FAIL - $name (expected '$pattern' $want)"
    echo "$out" | sed 's/^/       /'
    failures=$((failures + 1))
  fi
}

cd "$work"
git init -q -b main
git config user.name test
git config user.email test@example.com
mkdir -p docs/releases manifests/release
cp "$source_script" "$script"
echo "notes" > docs/releases/9.9.9.md
echo "v1" > spec.yaml
git add -A && git commit -q -m build
build="$(git rev-parse HEAD)"

expect "branch still at the build commit" "differs from build commit" absent "$(run --build-commit "$build")"

echo "bom" > docs/releases/9.9.9.yaml
git add -A && git commit -q -m bom
expect "only the BOM was added since the build (re-run)" "differs from build commit" absent "$(run --build-commit "$build")"

echo "v2" > spec.yaml
git add -A && git commit -q -m "later change"
out="$(run --build-commit "$build")"
expect "branch moved past the build commit" "differs from build commit" present "$out"
expect "the changed file is named" "spec.yaml" present "$out"
refused "branch moved past the build commit" "differs from build commit" "$out"

git checkout -q --orphan other && git commit -q --allow-empty -m unrelated && git branch -q -M other main
out="$(run --build-commit "$build")"
expect "build commit not on the branch" "is not an ancestor" present "$out"
refused "build commit not on the branch" "is not an ancestor" "$out"

[[ "$failures" -eq 0 ]] || { echo "$failures check(s) failed"; exit 1; }
echo "all checks passed"
