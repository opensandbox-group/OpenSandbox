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

# Run with bash. Requires Git, jq and mikefarah/yq v4.
set -euo pipefail
source "$(dirname "$0")/fixture.sh"

version=1.3.0-rc.1
bom="docs/releases/$version.yaml"
driver=manifests/release/create-umbrella-release.sh
mkdir -p manifests/release specs docs/releases
cp "$release_dir/create-umbrella-release.sh" "$release_dir/umbrella-release-rc.yaml.tmpl" manifests/release/
for chart in base controller server ingress-gateway node-agent fast-sandbox opensandbox; do
  mkdir -p "manifests/charts/$chart"
  echo "version: $version" > "manifests/charts/$chart/Chart.yaml"
done
for spec in sandbox-lifecycle.yml execd-api.yaml egress-api.yaml diagnostic-api.yml; do
  echo "# $spec" > "specs/$spec"
done
echo "Release candidate" > "docs/releases/$version.md"
git add .
git commit -qm "Build source"
build="$(git rev-parse HEAD)"
export RELEASE_BUILD_DATE=2026-01-01
digest="sha256:$(printf '%064d' 1)"
map="$fixture/digests.json"
yq -o=json '.images' manifests/release/umbrella-release-rc.yaml.tmpl |
  jq --arg digest "$digest" 'map({key: (.image | split("/") | last), value: $digest}) | from_entries' > "$map"
release=("$driver" --version "$version" --skip-remote-check --digests-manifest "$map")
"${release[@]}" --no-tags
landed="$(git rev-parse HEAD)"
[[ "$(yq -r '.metadata.gitCommit' "$bom")" == "$build" ]]
echo "# unrelated source change" >> specs/execd-api.yaml
git commit -qam "Drift outside the BOM"
drift="$(git rev-parse HEAD)"
git switch -q --detach "$landed"
echo "# edited after rendering" >> "$bom"
git commit -qam "Drift inside the BOM"
edited="$(git rev-parse HEAD)"

git switch -q --detach "$build"
git tag release-1.4.0
echo "dirty template" > manifests/release/umbrella-release-rc.yaml.tmpl
"${release[@]}" --verify-bom "$landed"
expect_failure "specs/execd-api.yaml" "${release[@]}" --verify-bom "$drift"
expect_failure "Rendered BOM differs" "${release[@]}" --verify-bom "$edited"
echo '{}' > "$map"
expect_failure 'sha256:PENDING' "${release[@]}" --verify-bom "$landed"
echo "PASS historical BOM, release-tree drift and incomplete digests"

git init -q --bare "$fixture/origin.git"
git remote add origin "$fixture/origin.git"
git tag release-1.3.1
git push -q origin --tags
check_publish() { "$driver" --version "$1" --check-publish "$2"; }
git tag -f release-1.4.0 "$drift"
check_publish 1.4.0 "$build"
[[ "$(git rev-parse release-1.4.0)" == "$drift" ]]
expect_failure "Tag release-1.4.0 points to" check_publish 1.4.0 "$landed"
git push -q origin "$drift:refs/tags/sdks/sandbox/go/v1.4.1"
expect_failure "Tag sdks/sandbox/go/v1.4.1 points to" check_publish 1.4.1 "$landed"
expect_failure "not greater" check_publish 1.3.2 "$build"
echo "PASS remote publication eligibility and tag conflicts"

git switch -qc release-1.3
export EMERGENCY_BACKPORT_CVE=CVE-2026-12345 GITHUB_REF_NAME=release-1.3 GITHUB_REF_TYPE=branch
for patch in 1.3.2 1.3.3; do
  echo "Fix for $EMERGENCY_BACKPORT_CVE" > "docs/releases/$patch.md"
done
git add docs/releases
git commit -qm "Document emergency fixes"
export BOM_COMMIT="$(git rev-parse HEAD)" VERSION=1.3.2 CHANNEL=stable GITHUB_SHA="$build"
check_publish "$VERSION" "$BOM_COMMIT"
# Mint the tags using the workflow step so retry checks consume its real trailer.
mint="$(yq -er '.jobs.release.steps[] | select(.name == "Mint umbrella and Go companion tags") | .run' \
  "$release_dir/../../.github/workflows/release-umbrella.yml")"
bash -eo pipefail -c "$mint"
check_publish "$VERSION" "$BOM_COMMIT"
[[ "$(git --git-dir="$fixture/origin.git" rev-parse 'sdks/sandbox/go/v1.3.2^{commit}')" == "$BOM_COMMIT" ]]
expect_failure "already been published" check_publish 1.3.3 "$BOM_COMMIT"
unset EMERGENCY_BACKPORT_CVE
expect_failure "original emergency backport setting" check_publish "$VERSION" "$BOM_COMMIT"
echo "PASS N-1 backport, same-version retry and one-shot limit"
