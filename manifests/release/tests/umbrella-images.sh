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

# Run with bash. Requires crane, Git, jq and mikefarah/yq v4.
set -euo pipefail
source "$(dirname "$0")/fixture.sh"

export GITHUB_REPOSITORY_OWNER=Fixture GITHUB_REPOSITORY=Fixture/repo GITHUB_RUN_ID=22
export RELEASE_VERSION=1.3.0-rc.1 IMAGE_TAG=staging-fixture PUSH=true
export RUNNER_TEMP="$fixture/tmp" GITHUB_OUTPUT="$fixture/output" DOCKER_CONFIG="$fixture/docker"
mkdir -p "$fixture/bin" "$DOCKER_CONFIG"
touch "$GITHUB_OUTPUT" "$fixture/writes"
git commit -q --allow-empty -m "Build source"
GITHUB_SHA="$(git rev-parse HEAD)"
export GITHUB_SHA
ln -s "$release_dir/.." manifests
images="$release_dir/umbrella-images.sh"
REAL_CRANE="$(command -v crane)"
export REAL_CRANE
"$REAL_CRANE" registry serve --address 127.0.0.1:0 > "$fixture/registry.log" 2>&1 &
registry_pid=$!
for ((i=0; i<100; i++)); do
  port="$(sed -n 's/.*serving on port \([0-9][0-9]*\).*/\1/p' "$fixture/registry.log")"
  [[ -n "$port" ]] && break
  sleep 0.05
done
[[ -n "$port" ]] || { cat "$fixture/registry.log" >&2; exit 1; }
export REGISTRY="127.0.0.1:$port" FIXTURE="$fixture"

# Forward production refs to three repositories on the loopback registry.
cat > "$fixture/bin/crane" <<'SH'
#!/usr/bin/env bash
set -eu
op="$1" ref="$2"
shift 2
case "$ref" in
  docker.io/opensandbox/*) mirror=hub ;;
  ghcr.io/fixture/opensandbox/*) mirror=ghcr ;;
  sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox/*) mirror=acr ;;
  *) echo "Unexpected registry ref: $ref" >&2; exit 1 ;;
esac
if [[ "$op" == tag ]]; then
  if [[ -f "$FIXTURE/interrupt" && "$mirror" == ghcr ]]; then
    echo "interrupted before GHCR tag" >&2
    exit 1
  fi
  echo "$ref" >> "$FIXTURE/writes"
fi
exec "$REAL_CRANE" "$op" "$REGISTRY/$mirror/${ref##*/}" "$@"
SH
# Run 11 holds the prior build receipt. The current run starts without one.
cat > "$fixture/bin/gh" <<'SH'
#!/usr/bin/env bash
set -eu
artifact="digest-pushed-${RELEASE_VERSION}-${DIGEST_GROUP}"
case "$1 $2" in
  "api --paginate")
    [[ " $* " == *" head_sha=$GITHUB_SHA "* ]]
    echo 11 ;;
  "api -X")
    [[ " $* " == *" name=$artifact "* ]]
    if [[ "$4" == */runs/11/artifacts && -f "$FIXTURE/saved.json" ]]; then echo 1; else echo 0; fi ;;
  "run download")
    [[ "$3" == 11 && "$5" == "$artifact" && "$6" == -D ]]
    mkdir -p "$7"
    cp "$FIXTURE/saved.json" "$7/digest-${DIGEST_GROUP}.json" ;;
  *) echo "Unexpected gh call: $*" >&2; exit 1 ;;
esac
SH
chmod +x "$fixture/bin/crane" "$fixture/bin/gh"
export PATH="$fixture/bin:$PATH"
tag="release-$RELEASE_VERSION"
for payload in staged conflict; do
  echo "$payload" > "$fixture/payload"
  tar -cf "$fixture/layer.tar" -C "$fixture" payload
  "$REAL_CRANE" append -f "$fixture/layer.tar" -t "$REGISTRY/seed:$payload"
done
# Exercise the multi-image build group, including a non-primary mirror.
export DIGEST_GROUP=fast-sandbox
"$images" restore
[[ ! -s "$GITHUB_OUTPUT" ]]
refs="$(manifests/release/build-fast-sandbox.sh --list-images)"
while IFS= read -r ref; do
  image="${ref##*/}"
  for mirror in hub ghcr acr; do
    "$REAL_CRANE" copy "$REGISTRY/seed:staged" "$REGISTRY/$mirror/${image%:*}:$IMAGE_TAG"
  done
done <<< "$refs"
"$images" record
receipt="digest-fast-sandbox.json"
jq -e --arg sha "$GITHUB_SHA" '.gitCommit == $sha and (.digests | length > 1)' "$receipt" >/dev/null
jq '.digests' "$receipt" > "$fixture/digests.json"
jq '.gitCommit = "incorrect"' "$receipt" > "$fixture/saved.json"
expect_failure "Invalid build record" "$images" restore
"$images" record
cp "$receipt" "$fixture/saved.json"
"$images" restore
[[ "$(cat "$GITHUB_OUTPUT")" == run=11 ]]
cmp "$receipt" "$fixture/saved.json"

mkdir -p docs/releases
jq '{images: with_entries(.value = {image: ("opensandbox/" + .key), digest: .value})}' \
  "$fixture/digests.json" > "docs/releases/$RELEASE_VERSION.yaml"
git add docs/releases
git commit -qm "Pin recorded digests"
bom_commit="$(git rev-parse HEAD)"
promote=("$images" promote "$fixture/digests.json")
verify=("$images" verify "$bom_commit")
last="$(jq -r 'keys[-1]' "$fixture/digests.json")"
"$REAL_CRANE" copy "$REGISTRY/seed:conflict" "$REGISTRY/acr/$last:$tag"
expect_failure "expected sha256:" "${promote[@]}"
[[ ! -s "$fixture/writes" ]]
mv "$fixture/saved.json" "$fixture/previous.json"
expect_failure "No build record" "$images" restore
mv "$fixture/previous.json" "$fixture/saved.json"
expected="$("$REAL_CRANE" digest "$REGISTRY/seed:staged")"
"$REAL_CRANE" tag "$REGISTRY/acr/$last@$expected" "$tag"

touch "$fixture/interrupt"
expect_failure "interrupted before GHCR tag" "${promote[@]}"
[[ "$(wc -l < "$fixture/writes")" -eq 1 ]]
expect_failure "Missing ghcr.io/" "${verify[@]}"
rm "$fixture/interrupt"
"${promote[@]}"
"${verify[@]}"
while IFS= read -r ref; do
  image="${ref##*/}"
  for mirror in hub ghcr acr; do
    [[ "$("$REAL_CRANE" digest "$REGISTRY/$mirror/${image%:*}:$tag")" == "$expected" ]]
  done
done <<< "$refs"
# Each missing tag is written once, including across the interrupted run.
[[ "$(wc -l < "$fixture/writes")" -eq "$(jq 'length * 3 - 1' "$fixture/digests.json")" ]]
cp "$fixture/writes" "$fixture/after-recovery"
"${promote[@]}"
cmp "$fixture/writes" "$fixture/after-recovery"
"$REAL_CRANE" copy "$REGISTRY/seed:conflict" "$REGISTRY/acr/$last:$tag"
expect_failure "expected sha256:" "${verify[@]}"
echo "PASS receipt restore, conflicting mirror, partial promotion, recovery and read-only retry verification"
