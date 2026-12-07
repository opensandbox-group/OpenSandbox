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

owner="$(printf '%s' "$GITHUB_REPOSITORY_OWNER" | tr '[:upper:]' '[:lower:]')"
registries=(docker.io/opensandbox "ghcr.io/$owner/opensandbox" sandbox-registry.cn-zhangjiakou.cr.aliyuncs.com/opensandbox)
release_tag="release-${RELEASE_VERSION}"

# Only an explicit registry "not found" response permits creation of a tag.
release_digest() {
  local result
  if result="$(crane digest "$1:$release_tag" 2>"$RUNNER_TEMP/crane-error")"; then
    printf '%s\n' "$result"
  elif ! tail -n 1 "$RUNNER_TEMP/crane-error" | grep -Eq '(MANIFEST_UNKNOWN|NAME_UNKNOWN):'; then
    cat "$RUNNER_TEMP/crane-error" >&2
    return 1
  fi
}

pending=()
check_targets() {
  local image expected registry repo actual
  jq -r 'to_entries[] | [.key, .value] | @tsv' "$1" > "$RUNNER_TEMP/images.tsv"
  while read -r image expected; do
    for registry in "${registries[@]}"; do
      repo="$registry/$image"
      actual="$(release_digest "$repo")"
      if [[ -z "$actual" && "${2:-}" == verify ]]; then
        echo "Missing $repo:$release_tag. Use Re-run all jobs to restore the recorded image tags." >&2
        exit 1
      elif [[ -z "$actual" ]]; then
        crane manifest "$repo@$expected" >/dev/null
        pending+=("$repo@$expected")
      elif [[ "$actual" != "$expected" ]]; then
        echo "$repo:$release_tag has digest $actual, expected $expected" >&2
        exit 1
      fi
    done
  done < "$RUNNER_TEMP/images.tsv"
}

if [[ "$1" == verify ]]; then
  bom_commit="${2:?expected verified BOM commit}"
  if ! git cat-file -e "${bom_commit}^{commit}" 2>/dev/null; then git fetch --no-tags origin "$bom_commit"; fi
  git show "${bom_commit}:docs/releases/${RELEASE_VERSION}.yaml" | yq -o=json '.images' | jq -e '
    [.[] | {key: (.image | split("/") | last), value: .digest}] | from_entries | select(length > 0)
  ' > "$RUNNER_TEMP/retry-digests.json"
  check_targets "$RUNNER_TEMP/retry-digests.json" verify
  exit 0
fi

if [[ "$1" == promote ]]; then
  check_targets "$2"
  (( ${#pending[@]} > 0 )) || exit 0
  for source in "${pending[@]}"; do
    actual="$(release_digest "${source%@*}")"
    if [[ -z "$actual" ]]; then
      crane tag "$source" "$release_tag"
    elif [[ "$actual" != "${source#*@}" ]]; then
      echo "${source%@*}:$release_tag changed to $actual before promotion" >&2
      exit 1
    fi
    actual="$(crane digest "${source%@*}:$release_tag")"
    [[ "$actual" == "${source#*@}" ]] || { echo "Digest changed after promoting $source: $actual" >&2; exit 1; }
  done
  exit 0
fi

manifest="digest-${DIGEST_GROUP}.json"
images=("$DIGEST_GROUP")
if [[ "$DIGEST_GROUP" == fast-sandbox ]]; then
  refs="$(manifests/release/build-fast-sandbox.sh --list-images)"
  images=()
  while IFS= read -r ref; do
    name="${ref##*/}"
    images+=("${name%:*}")
  done <<< "$refs"
fi

case "$1" in
  restore)
    # Search only dispatches of this workflow at the exact build commit.
    workflow="repos/$GITHUB_REPOSITORY/actions/workflows/release-umbrella.yml"
    runs="$(gh api --paginate -X GET "$workflow/runs" -f event=workflow_dispatch -f head_sha="$GITHUB_SHA" --jq ".workflow_runs[].id | select(. != $GITHUB_RUN_ID)")"
    artifact="digest-pushed-${RELEASE_VERSION}-${DIGEST_GROUP}"
    for run in "$GITHUB_RUN_ID" $runs; do
      count="$(gh api -X GET "repos/$GITHUB_REPOSITORY/actions/runs/$run/artifacts" -f name="$artifact" --jq '[.artifacts[] | select(.expired == false)] | length')"
      [[ "$count" != 0 ]] || continue
      gh run download "$run" -n "$artifact" -D "$RUNNER_TEMP/receipt"
      cp "$RUNNER_TEMP/receipt/$manifest" "$manifest"
      jq -e --arg sha "$GITHUB_SHA" --args '
        .gitCommit == $sha and (.digests | keys) == ($ARGS.positional | sort)
        and all(.digests[]; test("^sha256:[0-9a-f]{64}$"))
        and (.buildDate | test("^[0-9]{4}-[0-9]{2}-[0-9]{2}$"))
      ' "${images[@]}" < "$manifest" >/dev/null || { echo "Invalid build record $artifact from run $run" >&2; exit 1; }
      jq '.digests' "$manifest" > "$RUNNER_TEMP/recorded-digests.json"
      check_targets "$RUNNER_TEMP/recorded-digests.json"
      echo "run=$run" >> "$GITHUB_OUTPUT"
      exit 0
    done
    for image in "${images[@]}"; do
      for registry in "${registries[@]}"; do
        ref="$registry/$image"
        actual="$(release_digest "$ref")"
        [[ -z "$actual" ]] || { echo "No build record for $ref:$release_tag ($actual) at $GITHUB_SHA" >&2; exit 1; }
      done
    done
    ;;
  record)
    for image in "${images[@]}"; do
      if [[ "$PUSH" == true ]]; then
        digest="$(crane digest "docker.io/opensandbox/$image:$IMAGE_TAG")"
      else
        digest="$(docker image inspect --format '{{.Id}}' "opensandbox/$image:$IMAGE_TAG")"
      fi
      [[ "$digest" =~ ^sha256:[0-9a-f]{64}$ ]] || { echo "Invalid digest for $image: $digest" >&2; exit 1; }
      printf '%s\t%s\n' "$image" "$digest"
    done > "$RUNNER_TEMP/images.tsv"
    jq -Rn --arg sha "$(git rev-parse HEAD)" --arg date "$(date -u +%F)" '
      [inputs | split("\t") | {key: .[0], value: .[1]}] | {gitCommit: $sha, buildDate: $date, digests: from_entries}
    ' < "$RUNNER_TEMP/images.tsv" > "$manifest"
    ;;
  *) echo "Usage: $0 restore | record | promote <digest-map> | verify <bom-commit>" >&2; exit 2 ;;
esac
