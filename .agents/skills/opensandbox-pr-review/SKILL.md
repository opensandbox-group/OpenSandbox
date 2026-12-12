---
name: opensandbox-pr-review
version: 1.3.1
description: "Deep-review a GitHub PR in the OpenSandbox repository (评审 PR / review PR / 给我一份评审报告 / 中文报告 / 中英双语报告). Runs OCR tool review (when available, always locally) on the PR ref range, independently verifies every factual claim in code and tests (bug reproduction on the base commit, tests on the PR branch inside isolated worktrees — automatically offloaded to an OpenSandbox dev-studio sandbox via `osb` CLI whenever OPENSANDBOX_DEV_STUDIO_SANDBOX_SERVER, OPENSANDBOX_DEV_STUDIO_SANDBOX_APIKEY, and OPENSANDBOX_DEV_STUDIO_TEMPLATE are all set, with >60s commands run in background and redirected to log files), and produces a concise professional report — Markdown in chat plus a standalone HTML with Chinese/English toggle by default. The report leads with a value card sized to the PR type (bugfix — problem, is it real, fix, cost, test coverage; feature — motivation, public config and spec changes, compatibility, contract sync, test coverage), followed immediately (priority #2) by a mandatory security report covering sandbox/kernel escape, network security, malicious script/command/CI injection, and secrets/auth/multi-tenancy, and then severity-graded findings with exact file:line references."
---

# OpenSandbox PR Review (OCR + Manual Verification)

Deep review workflow for a GitHub PR against this repository: tool-assisted OCR review + independent manual verification + reproducible evidence + concise bilingual report organized around the PR's value. Reference example: PR #2979 (execd reply deadline fix).

## Input

| Item | Example | Required |
|---|---|---|
| PR URL or number | `https://github.com/opensandbox-group/OpenSandbox/pull/2979` | yes |
| Review focus / business context | "提出的问题是否成立，性能与兼容性影响" | no (default: full review) |
| Output requirements | 中文报告 / 中英双语 / 仅 Markdown | no (default: Chinese Markdown in chat + bilingual HTML file) |

## Principles

1. **Never trust the PR description.** Every factual claim (file:line, constant value, channel capacity, default timeout, enum) is verified at its definition site in code. Claims that cannot be resolved are dropped or marked as unverified — never paraphrased as fact.
2. **Reproduction first.** For a bug-fix PR, the new regression test must be run against the base commit and shown to fail there. A fix for a bug that cannot be reproduced is a red flag, reported explicitly.
3. **Isolated verification (Remote Dev-Studio Sandbox when configured, else Local Worktrees).** When `OPENSANDBOX_DEV_STUDIO_SANDBOX_SERVER`, `OPENSANDBOX_DEV_STUDIO_SANDBOX_APIKEY`, and `OPENSANDBOX_DEV_STUDIO_TEMPLATE` are all set and non-empty, provision a `dev-studio` sandbox via `osb` CLI and run **all code checkout/inspection, bug reproduction, test execution, coverage, and generator verification** inside that sandbox using `osb` CLI (`osb sandbox` / `osb command` / `osb file`). Only `gh` PR metadata queries (Step 1 / final `headRefOid` check — keeps GitHub credentials off the untrusted sandbox), OpenCodeReview (Step 4), and writing the final host HTML report (Step 7) stay on the host. When any of the three env vars is unset, run locally in detached worktrees without touching the user's working tree.
4. **Dual-channel review.** OCR tool review (via `tools.ocr_review` or the local `ocr` CLI — always run locally on the host) and own reading of the diff + full changed files are complementary. Both run whenever either OCR interface is available; conclusions merge. Only mark OCR skipped in the verification log when neither `tools.ocr_review` nor a local `ocr` binary is available.
5. **Value first, by PR type.** The first block after the verdict is a **value card**: a bugfix answers *what is broken → is it real → how is it fixed → what the fix costs → are the tests sufficient*; a feature answers *why it is needed (motivation / problem or OSEP roadmap role) → which public config / API / spec it adds or changes → defaults and compatibility → is the contract synced → are the tests sufficient*. Everything else in the report supports this card and the security report.
6. **Security second, always explicit.** Immediately after the value card, every review must produce a **Security Report** (second-highest priority in the report, never omitted). Explicitly audit the diff and full changed files across four threat domains — **sandbox/kernel escape & isolation**, **network security**, **malicious script/command/CI injection**, and **secrets/auth/multi-tenancy** — backed by exact `file:line` checks; mark untouched domains `N/A` rather than guessing, and escalate any Critical/High security finding directly into the verdict banner as a merge blocker.
7. **Report discipline.** Verdict first, value card #1, security report #2, exact `file:line` references, findings graded by severity, a verification log table, explicit annotation for checks not run — and brevity: a card row is at most 2 lines, a finding at most 2 lines, passing edge cases are counted rather than enumerated, and nothing repeats what the cards say.

## Execution Mode: Remote Dev-Studio Sandbox vs. Local

### Step 0: Detect mode and provision sandbox (when all 3 env vars are set)

Check the three environment variables before starting Step 1:

| Env var | Purpose |
|---|---|
| `OPENSANDBOX_DEV_STUDIO_SANDBOX_SERVER` | OpenSandbox server endpoint (`https://host[:port]`, `http://host[:port]`, or `host:port`) |
| `OPENSANDBOX_DEV_STUDIO_SANDBOX_APIKEY` | API key for authenticating `osb` CLI requests (never echo or log its value) |
| `OPENSANDBOX_DEV_STUDIO_TEMPLATE` | `dev-studio` Template ID (`tpl_...` / UUID, Ubuntu 24.04 image with OpenSandbox + `fast-sandbox` toolchains, `/workspace` repo + `/workspace/.fast-sandbox/src`, `/opt/cache/*` pre-warmed caches, `dockerd`, and `kind`) |

- **If all three env vars are non-empty → Remote Sandbox Mode**:
  - **Host stays strictly read-only / credential-scoped**: `gh` PR metadata & staleness checks (Step 1, Step 6), OpenCodeReview (Step 4), and writing the final HTML report (Step 7) run on the host — never pass GitHub tokens or `gh` auth into the sandbox where untrusted PR code executes.
  - **Everything else runs inside the sandbox via `osb` CLI**: fetching PR refs, building detached `review`/`baseline` worktrees, reading/searching full changed files, reproducing bugs on base, running tests/coverage/generators/Docker/kind (Steps 2, 3, 5).
  - Resolve `osb` (use `osb` on `PATH`, or fall back to `cli/.venv/bin/osb` or `uvx --from opensandbox-cli osb`; fail loudly if unavailable).
  - Normalize `OPENSANDBOX_DEV_STUDIO_SANDBOX_SERVER` into `OPEN_SANDBOX_PROTOCOL` + `OPEN_SANDBOX_DOMAIN`, export `OPEN_SANDBOX_API_KEY`, create the sandbox from the template (template mode requires an explicit `--timeout`), and verify health:

```bash
RAW_SERVER="${OPENSANDBOX_DEV_STUDIO_SANDBOX_SERVER%/}"
case "$RAW_SERVER" in
  https://*) export OPEN_SANDBOX_PROTOCOL="https"; export OPEN_SANDBOX_DOMAIN="${RAW_SERVER#https://}" ;;
  http://*)  export OPEN_SANDBOX_PROTOCOL="http";  export OPEN_SANDBOX_DOMAIN="${RAW_SERVER#http://}" ;;
  *)         export OPEN_SANDBOX_PROTOCOL="http";  export OPEN_SANDBOX_DOMAIN="$RAW_SERVER" ;;
esac
export OPEN_SANDBOX_API_KEY="$OPENSANDBOX_DEV_STUDIO_SANDBOX_APIKEY"

SBX_ID=$(osb sandbox create \
  --template "$OPENSANDBOX_DEV_STUDIO_TEMPLATE" \
  --timeout 60m \
  --ready-timeout 120s \
  -o json | jq -r '.id')
test -n "$SBX_ID" && test "$SBX_ID" != "null"
osb sandbox health "$SBX_ID" -o json
```

  - If the review runs close to the TTL, extend it with `osb sandbox renew "$SBX_ID" --timeout 60m -o json`.
  - **Always clean up** at the end of the review (even on failure or early abort) with `osb sandbox kill "$SBX_ID" -o json`, unless the user explicitly asks to keep the sandbox alive.

- **If any of the three env vars is unset or empty → Local Worktree Mode**: skip sandbox creation and execute Steps 1–5 locally as documented below.

### Command execution rules in Remote Sandbox Mode (`osb` CLI)

- **Short commands (expected ≤ 60s)**: run in foreground with `-o raw` and `--` separator:

```bash
osb command run "$SBX_ID" --workdir /workspace --timeout 60s -o raw -- bash -lc '<short-cmd>'
```

- **Long commands (expected > 60s — MANDATORY background + log file)**: any command that may exceed 60s (`go test -race`, multi-package suites, coverage runs, `./gradlew`, `dotnet build/test`, `uv sync`, `pnpm install`, `docker build`, `kind`, large `git fetch`, etc.) **MUST** run with `--background` and redirect stdout + stderr to a dedicated log file inside the sandbox (`/tmp/pr-${PR_NUM}-<task>.log`):

```bash
LOG_FILE="/tmp/pr-${PR_NUM}-<task>.log"
EXEC_ID=$(osb command run "$SBX_ID" --background --workdir /workspace -o json -- \
  bash -lc "set -o pipefail; <long-command> > '${LOG_FILE}' 2>&1" | jq -r '.execution_id')

# Poll status until .running == false (sleep 10–15s between polls; never busy-loop)
while true; do
  STATUS_JSON=$(osb command status "$SBX_ID" "$EXEC_ID" -o json)
  RUNNING=$(printf '%s' "$STATUS_JSON" | jq -r '.running')
  if [ "$RUNNING" = "false" ]; then
    EXIT_CODE=$(printf '%s' "$STATUS_JSON" | jq -r '.exit_code // "null"')
    echo "Finished: exit_code=${EXIT_CODE} log=${LOG_FILE}"
    break
  fi
  sleep 10
done

# Inspect the redirected log file (never rely on foreground streaming for >60s jobs)
osb file cat "$SBX_ID" "$LOG_FILE" -o raw
# Or for large logs, slice inside the sandbox:
osb command run "$SBX_ID" -o raw -- tail -n 200 "$LOG_FILE"
```

- **File inspection & transfer**: use `osb file cat "$SBX_ID" <path> -o raw`, `osb file search "$SBX_ID" <dir> --pattern "<glob>" -o json`, `osb command run "$SBX_ID" -o raw -- nl -ba <path>` / `rg`, `osb file upload`, and `osb file download` as appropriate.
- **Docker / `kind` inside the sandbox**: if the review or verification requires Docker or `kind`, first check whether `dockerd` is already running inside `$SBX_ID`; if not, launch it in the background with `/usr/local/bin/opensandbox-dev-entrypoint.sh sleep infinity` (running `sleep infinity` in `--background` keeps the non-interactive entrypoint alive so it does not trigger `stop_dockerd` on exit) and wait until `docker info` succeeds:

```bash
if ! osb command run "$SBX_ID" -o raw -- bash -lc 'docker info >/dev/null 2>&1'; then
  osb command run "$SBX_ID" --background -o json -- \
    bash -lc '/usr/local/bin/opensandbox-dev-entrypoint.sh sleep infinity > /tmp/dev-dockerd-boot.log 2>&1'
  osb command run "$SBX_ID" --timeout 60s -o raw -- bash -lc '
    for i in $(seq 1 60); do
      docker info >/dev/null 2>&1 && { echo "dockerd ready"; exit 0; }
      sleep 1
    done
    tail -n 50 /tmp/dev-dockerd-boot.log /var/log/dockerd.log 2>/dev/null || true
    exit 1
  '
fi
```

  If `dockerd` still cannot start (for example, sandbox runtime lacks DinD privileges or `/dev/kvm`), record Docker/kind checks as unrun/blocked in Section 4 with the exact error.

## Workflow

### Step 1: Gather PR metadata (host `gh`)

Fetch PR metadata on the host with `gh` (structured JSON — no HTML scraping; keeping `gh` on the host avoids putting GitHub credentials into a sandbox that runs untrusted PR code):

```bash
gh pr view <number> --repo opensandbox-group/OpenSandbox \
  --json title,body,author,baseRefName,baseRefOid,headRefName,headRefOid,headRepository,headRepositoryOwner,commits,files,labels,statusCheckRollup,reviews,comments
```

Extract from the output:

- Title, base branch (`baseRefName`), head branch (`headRefName`) plus pinned commit SHAs (`baseRefOid`, `headRefOid`), head repo/owner, author, commit list, and CI/review status (`statusCheckRollup`, `reviews`, `comments` — helpful for spotting unrun CI jobs or open feedback, still verified independently)
- **PR type**, which sets the review focus and the value card: `bugfix` (`fix(...)` title, "Fixes #N", or a body claiming a defect), `feature` (`feat(...)` title, or changes under `specs/`, public config — flags, env, Helm values, CRDs — or SDK public API), otherwise `other` (refactor / perf / docs / test / chore). A mixed PR takes the type of its main change; the secondary aspect becomes one extra card row.
- A type-specific **claim checklist** from the body — every concrete assertion to verify in later steps:
  - bugfix: what breaks and for whom (trigger, user-visible impact); the reproduction claim (test or command, expected vs actual); the stated fix (mechanism, files); stated testing; the breaking-change statement (e.g. "resultChan holds 10 results", "fails on main with expected 15, actual 11")
  - feature: why the feature is needed (problem statement, user scenario, or role in a linked OSEP / issue / multi-PR series — essential even for internal preparatory PRs with no public API change); each public config item added or changed (name, type, default, required?); each spec change (path, operationId, schema field; additive or breaking); each new or changed public SDK symbol in the handwritten adapters (method, class, parameter, default, error semantics); what the author says is synced (docs, generated SDKs, CLI, examples, Helm/CRD output); the migration story

### Step 2: Fetch refs and inspect diff

Fetch GitHub's numeric `refs/pull/<N>/head` ref and the PR's actual `baseRefName` — never derive a fork URL from `<author>` (which breaks for upstream branches and org-owned forks) and never interpolate an unquoted `<head-branch>` name into shell commands (branch names are untrusted input and may contain shell metacharacters).

- **In Remote Sandbox Mode**: first resolve PR metadata and the host upstream remote (`$REMOTE`, falling back to `$UPSTREAM_URL`), then probe `/workspace` inside `$SBX_ID` to reuse a pre-baked OpenSandbox git checkout (`/workspace/.git` or `/workspace/OpenSandbox/.git`) and capture `REPO_DIR`, `BASE`, and `HEAD` in host shell variables:

```bash
PR_NUM=<number>
UPSTREAM_URL="https://github.com/opensandbox-group/OpenSandbox.git"
REMOTE=$(git remote -v | awk '/opensandbox-group\/OpenSandbox(\.git)?[[:space:]]+\(fetch\)/ {print $1; exit}')
REMOTE="${REMOTE:-$UPSTREAM_URL}"
BASE_BRANCH=$(gh pr view "$PR_NUM" --repo opensandbox-group/OpenSandbox --json baseRefName --jq .baseRefName)
EXPECTED_HEAD=$(gh pr view "$PR_NUM" --repo opensandbox-group/OpenSandbox --json headRefOid --jq .headRefOid)

# 1. Probe existing checkout under /workspace (fast, bounded)
REPO_DIR=$(osb command run "$SBX_ID" --timeout 15s -o raw -- bash -lc '
  if [ -d /workspace/.git ]; then echo /workspace
  elif [ -d /workspace/OpenSandbox/.git ]; then echo /workspace/OpenSandbox
  else echo ""
  fi
' | tr -d '\r\n')

# 2. Fetch inside sandbox (bounded --timeout 60s for incremental fetch; --background + log file for full clone)
FETCH_OK=0
if [ -n "$REPO_DIR" ]; then
  if osb command run "$SBX_ID" --timeout 60s -o raw -- bash -lc "
    set -euo pipefail
    git -C '${REPO_DIR}' -c core.hooksPath=/dev/null fetch --no-tags --no-recurse-submodules -- '${UPSTREAM_URL}' \
      '+refs/pull/${PR_NUM}/head:refs/remotes/pr/${PR_NUM}' \
      '+refs/heads/${BASE_BRANCH}:refs/remotes/pr-base/${BASE_BRANCH}'
  "; then
    FETCH_OK=1
  fi
else
  REPO_DIR="/workspace/OpenSandbox"
  CLONE_LOG="/tmp/pr-${PR_NUM}-clone.log"
  EXEC_ID=$(osb command run "$SBX_ID" --background -o json -- bash -lc "
    set -euo pipefail
    {
      mkdir -p /workspace
      git -c core.hooksPath=/dev/null clone --no-tags '${UPSTREAM_URL}' '${REPO_DIR}'
      git -C '${REPO_DIR}' -c core.hooksPath=/dev/null fetch --no-tags --no-recurse-submodules -- '${UPSTREAM_URL}' \
        '+refs/pull/${PR_NUM}/head:refs/remotes/pr/${PR_NUM}' \
        '+refs/heads/${BASE_BRANCH}:refs/remotes/pr-base/${BASE_BRANCH}'
    } > '${CLONE_LOG}' 2>&1
  " | jq -r '.execution_id')
  # Poll osb command status (bounded, e.g. up to 5 min); if exit_code == 0 set FETCH_OK=1, else inspect $CLONE_LOG and fall back below
fi

if [ "$FETCH_OK" = "1" ]; then
  BASE=$(osb command run "$SBX_ID" --timeout 15s -o raw -- bash -lc "git -C '${REPO_DIR}' merge-base 'refs/remotes/pr-base/${BASE_BRANCH}' 'refs/remotes/pr/${PR_NUM}'" | tr -d '\r\n')
  HEAD=$(osb command run "$SBX_ID" --timeout 15s -o raw -- bash -lc "git -C '${REPO_DIR}' rev-parse 'refs/remotes/pr/${PR_NUM}'" | tr -d '\r\n')
  test "$HEAD" = "$EXPECTED_HEAD"
fi
```

  - **Network-restricted / air-gapped sandbox fallback** (when `FETCH_OK=0` due to DNS/network errors or timeout): run a read-only `git fetch` on the host using `$REMOTE` (never touching the host working tree — this also populates the host object store for Step 4 local OCR), build a minimal incremental `git bundle` (or full bundle if `/workspace` had no pre-baked repo), upload via `osb file upload`, and capture `BASE` / `HEAD` on the host:

```bash
if [ "$FETCH_OK" != "1" ]; then
  git -c core.hooksPath=/dev/null fetch --no-tags --no-recurse-submodules -- "$REMOTE" \
    "+refs/pull/${PR_NUM}/head:refs/remotes/pr/${PR_NUM}" \
    "+refs/heads/${BASE_BRANCH}:refs/remotes/pr-base/${BASE_BRANCH}"
  BASE=$(git merge-base "refs/remotes/pr-base/${BASE_BRANCH}" "refs/remotes/pr/${PR_NUM}")
  HEAD=$(git rev-parse "refs/remotes/pr/${PR_NUM}")
  test "$HEAD" = "$EXPECTED_HEAD"

  BUNDLE="${TMPDIR:-/tmp}/pr-${PR_NUM}.bundle"
  rm -f "$BUNDLE"
  HAS_SBX_REPO=$(osb command run "$SBX_ID" --timeout 15s -o raw -- bash -lc "[ -d '${REPO_DIR}/.git' ] && echo yes || echo no" | tr -d '\r\n')
  if [ "$HAS_SBX_REPO" = "yes" ]; then
    SBX_HAS_BASE=$(osb command run "$SBX_ID" --timeout 15s -o raw -- bash -lc "git -C '${REPO_DIR}' cat-file -e '${BASE}^{commit}' 2>/dev/null && echo yes || echo no" | tr -d '\r\n')
    if [ "$SBX_HAS_BASE" = "yes" ]; then
      git bundle create "$BUNDLE" "${BASE}..refs/remotes/pr/${PR_NUM}"
    else
      SBX_HEAD=$(osb command run "$SBX_ID" --timeout 15s -o raw -- bash -lc "git -C '${REPO_DIR}' rev-parse HEAD" | tr -d '\r\n')
      git bundle create "$BUNDLE" "^${SBX_HEAD}" "refs/remotes/pr/${PR_NUM}" "refs/remotes/pr-base/${BASE_BRANCH}"
    fi
    osb file upload "$SBX_ID" "$BUNDLE" "/tmp/pr-${PR_NUM}.bundle" -o json
    osb command run "$SBX_ID" --timeout 60s -o raw -- bash -lc "
      set -euo pipefail
      git -C '${REPO_DIR}' -c core.hooksPath=/dev/null fetch --no-tags '/tmp/pr-${PR_NUM}.bundle' 'refs/remotes/pr/${PR_NUM}:refs/remotes/pr/${PR_NUM}'
      test \"\$(git -C '${REPO_DIR}' rev-parse 'refs/remotes/pr/${PR_NUM}')\" = '${EXPECTED_HEAD}'
    "
  else
    git bundle create "$BUNDLE" "refs/remotes/pr/${PR_NUM}" "refs/remotes/pr-base/${BASE_BRANCH}"
    osb file upload "$SBX_ID" "$BUNDLE" "/tmp/pr-${PR_NUM}.bundle" -o json
    osb command run "$SBX_ID" --timeout 60s -o raw -- bash -lc "
      set -euo pipefail
      mkdir -p '${REPO_DIR}' && git -C '${REPO_DIR}' init -q
      git -C '${REPO_DIR}' -c core.hooksPath=/dev/null fetch --no-tags '/tmp/pr-${PR_NUM}.bundle' \
        'refs/remotes/pr/${PR_NUM}:refs/remotes/pr/${PR_NUM}' \
        'refs/remotes/pr-base/${BASE_BRANCH}:refs/remotes/pr-base/${BASE_BRANCH}'
      test \"\$(git -C '${REPO_DIR}' rev-parse 'refs/remotes/pr/${PR_NUM}')\" = '${EXPECTED_HEAD}'
    "
  fi
  rm -f "$BUNDLE"
fi
```

  When the sandbox is offline, also pass offline flags so package managers use the pre-warmed `/opt/cache/*` caches instead of stalling on network retries (e.g. `uv sync --frozen --offline` / `uv run --offline`, `pnpm install --offline --frozen-lockfile`, `GOPROXY=off`, `./gradlew --offline`).

  Inspect the log/diff and create the detached review and baseline worktrees inside `$SBX_ID` using the host-captured `REPO_DIR`, `BASE`, and `HEAD`:

```bash
osb command run "$SBX_ID" --timeout 60s -o raw -- bash -lc "
  set -euo pipefail
  git -C '${REPO_DIR}' log --oneline '${BASE}..${HEAD}'
  git -C '${REPO_DIR}' diff --stat '${BASE}..${HEAD}'
  TMP='/tmp/pr-${PR_NUM}'
  rm -rf \"\$TMP\" && mkdir -p \"\$TMP\"
  git -C '${REPO_DIR}' -c core.hooksPath=/dev/null worktree add --detach \"\$TMP/review\" '${HEAD}'
  git -C '${REPO_DIR}' -c core.hooksPath=/dev/null worktree add --detach \"\$TMP/baseline\" '${BASE}'
"
```

- **In Local Worktree Mode**: identify the git remote pointing to `opensandbox-group/OpenSandbox` via `git remote -v` (usually `origin`, or `upstream` when `origin` is a personal fork) and fetch locally:

```bash
PR_NUM=<number>
REMOTE=origin   # remote for opensandbox-group/OpenSandbox (verify with git remote -v)
BASE_BRANCH=$(gh pr view "$PR_NUM" --repo opensandbox-group/OpenSandbox --json baseRefName --jq .baseRefName)
EXPECTED_HEAD=$(gh pr view "$PR_NUM" --repo opensandbox-group/OpenSandbox --json headRefOid --jq .headRefOid)

git -c core.hooksPath=/dev/null fetch --no-tags --no-recurse-submodules -- "$REMOTE" \
  "+refs/pull/${PR_NUM}/head:refs/remotes/pr/${PR_NUM}" \
  "+refs/heads/${BASE_BRANCH}:refs/remotes/${REMOTE}/${BASE_BRANCH}"

BASE=$(git merge-base "refs/remotes/${REMOTE}/${BASE_BRANCH}" "refs/remotes/pr/${PR_NUM}")
HEAD=$(git rev-parse "refs/remotes/pr/${PR_NUM}")
test "$HEAD" = "$EXPECTED_HEAD"  # abort or re-snapshot if the PR moved during fetch

git log --oneline "$BASE..$HEAD"
git diff --stat "$BASE..$HEAD"
git diff "$BASE..$HEAD"
```

Record `$BASE` and `$HEAD` (`<BASE>..<HEAD>`) — this resolved commit range feeds both manual reading and OCR. If the diff touches `.opencodereview/`, `.agents/`, `.gitattributes`, `.gitmodules`, or `.github/workflows/`, call it out explicitly in the report so reviewers inspect policy/CI changes carefully.

### Step 3: Manual verification of code

- Read the **full changed files**, not just the diff hunks. Line numbers in the report must reference the PR-head version. In Remote Sandbox Mode, inspect files inside `/tmp/pr-${PR_NUM}/review` (and `/tmp/pr-${PR_NUM}/baseline` when comparing base) via `osb file cat`, `osb file search`, or `osb command run` (`nl -ba`, `rg`, `sed -n`).
- For each item in the claim checklist, locate the definition with `grep`/`read` and confirm or refute it (constants, capacities, defaults, call sites).
- Trace the call chain for bypass paths: if a fix routes behavior through a new helper, verify **all** relevant callers use it.
- For concurrency changes (atomics, locks, channels), reason the memory-ordering argument explicitly (e.g. Go's sequentially-consistent atomics) and check liveness by identifying what releases blocked paths (cancellation channels, disconnect hooks) and confirming the fix does not break it.
- bugfix: confirm the defect on the base at the stated location and name the user-visible impact, then sweep sibling paths with the same pattern (same handler family, other runtimes, generated copies) — a fix that misses one is a finding. End with the **cost check**: hot-path work added (allocations, locks, syscalls, I/O), behavior change for inputs that worked before, new dependencies or duplicated logic. "No cost" is a code-backed statement, not an assumption.
- feature: verify the stated motivation and scope against the linked OSEP, issue, or surrounding code (especially for internal/foundational PRs that add no public surface yet); for each public config item, locate the definition (flag registration, struct tag, env read, Helm `values.yaml`, CRD schema) and confirm name, type, default, and whether it is required; for each spec change, classify it additive or breaking (removed or renamed field, tightened validation, changed default, new required field, changed status code); for each public SDK symbol, read the handwritten adapter rather than only the generated client — signature, defaults, error semantics, cross-language parity — and check its docs and examples; check derived outputs were regenerated (SDK clients, Helm README, CRD manifests) and `docs/` updated, per the repo's source-of-truth table.
- **Security audit** (feeds Section 2: Security Report — second-highest priority, always run): inspect the diff and full changed files across four threat domains and record exact `file:line` evidence for every touched surface (mark untouched domains `N/A`):
  - **Sandbox / kernel escape & isolation**: namespaces, cgroups, seccomp, AppArmor/SELinux, Linux capabilities (`CAP_*`), privileged flags, userns/UID mapping, `bwrap`/gVisor/Kata/KVM/fast-sandbox boundaries, `/proc`/`/sys`/device exposure, bind mounts, symlink/path traversal (e.g. `execd` filesystem APIs escaping sandbox root or writing host paths).
  - **Network security & boundaries**: egress policy bypass (`components/egress`: DNS/IP/SNI/CIDR filtering, MITM proxy & CA trust chain, SSRF to host/metadata `169.254.169.254`/Kubernetes API), ingress gateway (`components/ingress`: routing/Host/header spoofing, auth/token bypass, WebSocket/SSE upgrade smuggling, cross-sandbox traffic leakage), unauthenticated or weakened control-plane/`execd`/fastpath endpoints, TLS verification disabled or downgraded.
  - **Malicious script, command & supply-chain injection**: shell/command injection (unquoted interpolation of untrusted input — branch names, sandbox IDs, env vars, filenames, args — into `sh -c`/`bash`/subprocesses), GitHub Actions `${{ github.event.* }}` script injection, template/HTML/XSS/YAML/Helm/MITM-script/bootstrap injection, and CI/agent-policy/supply-chain tampering (`.github/workflows/`, `.agents/`, `.opencodereview/`, `Dockerfile`, unpinned actions/images, `curl | sh`).
  - **Secrets, auth & multi-tenancy**: credential/token leakage in logs, error messages, or env inheritance into sandboxed processes (e.g. `execd`/`bwrap` stripping control-plane or credential-vault secrets), Kubernetes RBAC over-permissioning, ServiceAccount token mounting into sandbox pods, cross-tenant IDOR, and resource-exhaustion/DoS risks when runtime or server limits change.
- **Coverage check** (feeds the card's `测试覆盖` row): map every behavior the PR changes to the test that pins it — each fixed or added path (including the sibling paths from the sweep), the default / unset behavior of each new config item, and the negative cases (invalid input, empty or boundary values, error branches). Then measure where the module has a coverage runner: Go — `go test -coverpkg=./<dir>/... -coverprofile=cover.out ./<dir>/...` over the changed package *and* the packages whose tests exercise it (router-level tests live outside the package they cover, so without `-coverpkg` their runs are not counted), read `go tool cover -func cover.out` for the changed functions, and grep a new branch's line range in `cover.out` — the merged profile repeats each block once per test binary, and the block is covered when any of those lines has a count above 0; Python — `pytest --cov`; TypeScript — the module's coverage script. Report ✓ (every changed path pinned, the regression test fails on base, the new branches execute), △ (name what is missing), or ✗ (no test for the main change).

### Step 4: OCR tool review (always local on host)

Run OCR **locally on the host** (even in Remote Sandbox Mode) over the Step 2 commit range (`$BASE` / `$HEAD`) using whichever interface is available in the current environment. In Remote Sandbox Mode, if `$BASE` or `$HEAD` is not yet in the host git object store, first run a read-only host fetch using the `$REMOTE` resolved in Step 2 (falling back to `https://github.com/opensandbox-group/OpenSandbox.git`, never touching the host working tree): `git -c core.hooksPath=/dev/null fetch --no-tags --no-recurse-submodules -- "${REMOTE:-https://github.com/opensandbox-group/OpenSandbox.git}" "+refs/pull/${PR_NUM}/head:refs/remotes/pr/${PR_NUM}" "+refs/heads/${BASE_BRANCH}:refs/remotes/pr-base/${BASE_BRANCH}"`.

1. **Runtime tool** (when `tools.ocr_review` is exposed inside `execute`):

```js
const res = await tools.ocr_review({
  from: "<BASE>",
  to: "<HEAD>",
  background: "<PR context: claimed problem + fix summary + numbered review-focus questions>",
  timeoutMinutes: 5,
  concurrency: 2
});
return res;
```

2. **Local `ocr` CLI** (fallback when `tools.ocr_review` is not registered — write to a file via `--output` to avoid stdout truncation, never pipe through `head`/`tail`):

```bash
OCR_OUT="${TMPDIR:-/tmp}/pr-${PR_NUM}-ocr.json"
ocr review --from "$BASE" --to "$HEAD" \
  --analysis --format json --audience agent \
  --output "$OCR_OUT" \
  --background "<PR context: claimed problem + fix summary + numbered review-focus questions>" \
  --timeout 5 --concurrency 2
```

The `background` should carry: one-paragraph problem statement, what the fix does, and specific questions (is the race real / is the ordering correct / liveness risk / bypass paths / performance / compatibility / security risks: sandbox or kernel escape, network/egress/ingress bypass, command/script/CI injection, secret or auth leakage). If a range run is interrupted, resume with `ocr review --resume <id>` instead of restarting from scratch.

- **Coverage check on OCR output**: inspect `review_status` and `manifest.coverage` in the result JSON; if any files were skipped or hit `failed(budget)`, record the gap explicitly in the verification log rather than treating OCR as complete.
- **Verification discipline**: treat every OCR comment (including low-severity ones) as a claim to verify against code — do not copy blindly, and do not silently drop a claim without specific contradicting evidence (an unrelated passing test or a single unsuccessful attempt does not refute it; report unresolved claims as uncertain with what evidence would settle them). Keep static source observations distinct from reproduced runtime behavior. When a comment has `start_line == 0` and `end_line == 0`, locate the relevant section from context and report at file level if the exact line remains uncertain.
- Only when neither `tools.ocr_review` nor the local `ocr` CLI is available (or configured), mark OCR as not run in the verification log and proceed with Step 3's manual review.

### Step 5: Independent verification in worktrees (or Remote Sandbox)

- **In Remote Sandbox Mode**: run all verification, bug reproduction, coverage, and generator checks inside `$SBX_ID` using `/tmp/pr-${PR_NUM}/review/<module>` and `/tmp/pr-${PR_NUM}/baseline/<module>` via `osb command run`. Remember the **> 60s rule**: launch test suites, builds, coverage runs, or Docker/kind checks with `osb command run "$SBX_ID" --background ...` redirecting output to `/tmp/pr-${PR_NUM}-<task>.log`, poll `osb command status "$SBX_ID" "$EXEC_ID" -o json`, and read the log file once finished. Example (Go module):

```bash
# a) PR branch tests (background + redirected log file)
LOG_REVIEW="/tmp/pr-${PR_NUM}-review-test.log"
EXEC_ID=$(osb command run "$SBX_ID" --background --workdir "/tmp/pr-${PR_NUM}/review/<module>" -o json -- \
  bash -lc "set -o pipefail; { go test -race -run '<NewTestName>' -count=3 ./<pkg>/ && go test -race ./<pkg>/...; } > '${LOG_REVIEW}' 2>&1" | jq -r '.execution_id')
# Poll `osb command status "$SBX_ID" "$EXEC_ID" -o json` until running == false, then read $LOG_REVIEW via `osb file cat`

# b) Base commit bug reproduction: transplant base-compatible regression test; expect COMPILE PASS + assertion FAILURE
LOG_BASE="/tmp/pr-${PR_NUM}-base-repro.log"
EXEC_ID=$(osb command run "$SBX_ID" --background --workdir "/tmp/pr-${PR_NUM}/baseline/<module>" -o json -- \
  bash -lc "cp '/tmp/pr-${PR_NUM}/review/<module>/<pkg>/<new_test>.go' './<pkg>/' && go test -run '<NewTestName>' -count=2 ./<pkg>/ > '${LOG_BASE}' 2>&1" | jq -r '.execution_id')
# Poll status and read $LOG_BASE via `osb file cat`
```

  (Avoid shell-quoting pitfalls: keep the entire command and `> '/tmp/...' 2>&1` inside the single `bash -lc "..."` payload string.)

- **In Local Worktree Mode**: create a dedicated temporary root under `${TMPDIR:-/tmp}` with `mktemp -d` (so unset `TMPDIR` on Linux/containers never falls back to `/`), quote every `"$TMP"` expansion, and run tests from inside each worktree's affected module directory (`git worktree add` does not change directories, and OpenSandbox has no root `go.mod` or `go.work`).

```bash
TMP=$(mktemp -d "${TMPDIR:-/tmp}/pr-${PR_NUM}.XXXXXX")
git -c core.hooksPath=/dev/null worktree add --detach "$TMP/review"   "$HEAD"
git -c core.hooksPath=/dev/null worktree add --detach "$TMP/baseline" "$BASE"

# a) PR branch: enter the review worktree and affected module directory (Go example; e.g. MODULE=components/execd)
(
  cd "$TMP/review/<module>"
  go test -race -run '<NewTestName>' -count=3 ./<pkg>/
  go test -race ./<pkg>/...                      # package-scoped suite
)

# b) Base: transplant a base-compatible regression test; expect COMPILE PASS + expected assertion FAILURE
cp "$TMP/review/<module>/<pkg>/<new_test>.go" "$TMP/baseline/<module>/<pkg>/"
(
  cd "$TMP/baseline/<module>"
  go test -run '<NewTestName>' -count=2 ./<pkg>/
)

# c) always clean up
git worktree remove --force "$TMP/review"
git worktree remove --force "$TMP/baseline"
rmdir "$TMP"
```

- The snippet above uses Go as an example; for Python (`server/`, `sdks/sandbox/python`, etc.), TypeScript, or other modules, enter `"$TMP/review/<module>"` and `"$TMP/baseline/<module>"` and run that module's native test runner.
- Prefer package-scoped before full-suite runs (repo working principle).
- On the base commit, a build/compile failure (for example, when a copied `*_test.go` references a new helper or API introduced by the PR) does **not** count as bug reproduction — require clean compilation followed by the expected assertion/behavior failure, transplanting only a base-compatible reproduction test when needed.
- If the new test **passes** on the base, the bug claim is unproven — investigate (flaky test? wrong repro?) and say so in the report.
- feature: run the tests that exercise the new behavior and confirm the defaults from the definition sites (or by running with the new item unset). When the PR changes a generator's source of truth, run the generator in the review worktree and compare with `git diff --exit-code` plus `git status --porcelain` — any diff, staged entry, or untracked `??` output (a file the PR forgot to add) is a finding; plain `git diff` exits 0 for a brand-new untracked file.
- Run the coverage measurement from Step 3 in the review worktree (never in the user's working tree) and delete the profile afterwards; the changed package plus the packages that test it is enough, no module-wide run.
- Checks not run locally (golint, full `go test ./...`) may cite the author's claims but must be marked as such.

- **Collect execution environment facts (for Section 4 — mandatory in both Sandbox and Local modes)**: record exact environment info where reproduction and tests actually ran — never leave it blank:
  - **Remote Sandbox Mode**: mode (`OpenSandbox Dev-Studio Sandbox`), `template` (`$OPENSANDBOX_DEV_STUDIO_TEMPLATE`), `sandbox` (`$SBX_ID`), `server` (`$OPEN_SANDBOX_DOMAIN`, never API key), OS/arch/kernel inside the sandbox (`uname -srm` + `/etc/os-release` `PRETTY_NAME`), actual versions of the toolchains exercised (e.g. `go version`, `python3 --version`, `node -v`, `dotnet --version`, `java -version`, `docker --version` when used), OCR location (`Host local`), and cleanup status (`sandbox killed`).
  - **Local Worktree Mode**: mode (`Local Host Worktree`), host OS/arch/kernel (`sw_vers` / `/etc/os-release` + `uname -srm`), actual versions of the toolchains exercised, OCR location (`Host local` / `skipped`), and cleanup status (`worktree removed`).

### Step 6: Compose the report

Concise, scannable, high-signal, human-readable — a reviewer should grasp the verdict, core change, security posture, blockers, and execution environment within 10 seconds. Verdict + glance strip first, value card #1, security report #2, findings #3, verification & environment #4. Structure:

1. **Header + verdict banner + 4-item glance strip** — PR title/branch, size (`commits · files · +x/−y`), review range, method; one prominent status-tinted verdict banner (e.g. `✅ 推荐合入` / `⚠️ 有条件合入` / `❌ 不建议合入`) with its one-line reason and any merge condition (e.g. "CI `action_required`, needs approval"); immediately followed by a compact **4-item glance strip** (in Markdown: a single compact summary table or 4 bold pills; in HTML: `.glance` 4-tile grid): `变更验证` · `安全结论` · `发现统计` · `执行环境` (`Dev-Studio 沙箱` or `本机 Worktree`). Any Critical/High security finding from Section 2 blocks merge and must be highlighted in red in the banner. Before finalizing, re-check `headRefOid` on the host via `gh pr view "$PR_NUM" --repo opensandbox-group/OpenSandbox --json headRefOid --jq .headRefOid` — if the PR head moved during the review, flag the report as `stale` in red so readers know the verdict applies to the pinned SHA. The banner is the conclusion — no closing section restates it.
2. **1. 变更内容 / What changed** — opens with the highlighted **value card**, then at most 3–5 concise bullets of what was done and where (`file:line`) — omit anything already stated in the value card. The card is a two-column table in Markdown (`label | content`) and a highlighted grid in HTML, titled with the PR type; each row ends with a ✓ / △ / ✗ verdict where one applies:
   - bugfix — `修复的问题` (what breaks and the user-visible impact) · `问题是否成立` (✓ / △ / ✗ plus the decisive evidence, e.g. "`TestX` fails on base: expected 200, actual 206") · `修复方式` (mechanism + file:line) · `引入的成本` (性能 / 兼容 / 复杂度, each ✓ or ⚠ with one clause) · `测试覆盖` (✓ / △ / ✗: which changed paths are pinned, does the regression fail on base, measured coverage of the new branches)
   - feature — `动机与定位` (why this feature is needed: user problem, scenario, or role in an OSEP / multi-PR series) · `新增或变更的公开面` (each config key / flag / env / Helm value / API field / operationId / SDK method with type and default) · `默认值与兼容性` (additive or breaking; is the old behavior kept when unset?) · `契约同步` (spec / docs / SDK / CLI / examples, each ✓ or ✗ with file refs) · `测试覆盖` (✓ / △ / ✗: each new item and its default tested? generated output verified?) · optional `迁移`
   - other — `目的` · `影响面` · `风险` · `测试覆盖` when behavior changed
3. **2. 安全报告 / Security Report** (**priority #2 — mandatory for every PR**) — opens with a highlighted **security card** (two-column table in Markdown, status-bordered grid in HTML): `安全结论` (`✓ PASS` / `⚠ WARN` / `✗ BLOCK` + one-line attack-surface summary) · `沙箱逃逸与内核隔离` (namespaces, cgroups, seccomp, caps, mounts, path traversal, runtime isolation) · `网络安全与边界` (egress bypass, SSRF, ingress routing/auth, TLS/MITM, cross-sandbox isolation) · `恶意脚本与注入风险` (command/shell injection, CI workflow injection, template/script/supply-chain tampering) · `凭据、权限与多租户` (secret/token leakage, env stripping, RBAC, cross-tenant access, DoS). Each domain row carries a `✓` / `⚠` / `✗` / `N/A` badge (use muted `b-na` in HTML for untouched `N/A` domains with one short phrase so real alerts stand out) and ≤2 lines of code-backed evidence (`file:line` when touched). Directly under the card, list any security findings graded by severity (badge + `file:line` + 攻击面/风险 → 建议 + 本次引入 / 基线已有); write "无新增安全发现" when clean. For pure docs/test/chore PRs with no security surface, still emit this section with `✓` / `N/A` so reviewers see the audit ran.
4. **3. 发现 / Findings** — non-security findings by severity (do not duplicate security findings already reported in Section 2); each: severity badge (`f-crit`/`f-high`/`f-med`/`f-low` left accent in HTML) + `file:line` + 1-line `现象 → 建议` (`本次引入` / `基线已有`, decides blocking vs follow-up); write "无" when clean.
5. **4. 验证记录与环境 / Verification & Environment** — opens with a compact **执行环境 / Environment** block (always present for both Remote Sandbox and Local Host: execution mode + template/sandbox/server or Local Worktree, OS/arch/kernel, exercised toolchain versions, OCR host status, cleanup status), followed by the verification log table (`检查项 | 执行位置 | 结果`, clearly tagging `沙箱 · PR head`, `沙箱 · Base`, `本机 · PR head`, `宿主机 · OCR`, with unrun items marked `⚠️` and citing reason/author claim).
6. **5. 证据 / Evidence** (optional; collapsed in HTML) — base-reproduction output, mechanism traces, security PoC/trace, edge-case / bypass / concurrency reasoning, kept only when a card row or a finding depends on it.

Writing rules: short sentences, scannable layout, zero fluff, every code reference exact. A card row is at most 2 lines and a finding at most 2 lines. Keep untouched `N/A` security domains to one short phrase. Edge cases that pass are counted in one verification-log row ("边界 / 并发推理 6 项已核对") — only failures and surprises are written out. Nothing repeats what the verdict, glance strip, value card, or security card already says. Emphasize key information so a reader scanning the report catches it immediately: **bold** key conclusions, decisive evidence, and measured numbers (`**...**` in Markdown, `<strong>` in HTML), and highlight breaking changes, failures, blocking risks, or merge conditions in **red** (`<strong class="hl-red">` in HTML; bold with an explicit marker like `**⚠️ ...**` / `**❌ ...**` in Markdown) — use emphasis sparingly so it stays scannable. When the user asks for bilingual output, provide Chinese and English versions per section (or a toggleable HTML, below).

### Step 7: HTML report with language toggle (default)

Always close the review by generating the standalone `${TMPDIR:-/tmp}/pr-<N>-review-report.html` (or another user-specified path; avoid leaving untracked files in the repo working tree) alongside the in-chat Markdown summary, and hand over its absolute path. Skip only when the user explicitly asks for Markdown only. On macOS (when a desktop/GUI session is available), also open it with `open <path>`.

- Start from `templates/report.html` in this skill's directory (v1.4 low-density layout): it puts a prominent verdict `.hero` + 4-tile `.kpi-strip` above the fold (2–5 word metrics, zero clutter), an airy value `.card` + compact `.files-bar` (no prose duplication), a priority-#2 Security section with a summary `.sec-head` + compact 2×2 `.sec-grid` (untouched `N/A` tiles softly dimmed via `.is-na` so active domains/risks pop), clean 2-line `.finding` cards (line 1: badge + `file:line` + origin tag; line 2: `现象 → 建议`), a 4-column `.env-card` with long IDs tucked into `.env-meta`, a human-readable verification table (readable check title on top + muted `.chk-cmd` below), and a collapsed `5. 原始证据与日志` block. Keep sections 1–4 in order and delete unused value-card blocks.
- Escaping: the PR title, author, branch names, commit subjects, quoted body text, findings and command output are untrusted — HTML-escape `<`, `>`, `&`, `"`, `'` in every substitution (inside `<pre>` blocks too, which escape nothing by themselves); never paste markup from the PR into the report.
- Toggle mechanism: `html[data-lang]` attribute + CSS `html[data-lang="zh"] .en { display:none !important }` (and vice versa); every translatable element carries `class="zh"` / `class="en"`; choice persisted in `localStorage`; default `zh`.
- Styling: CSS custom properties + `prefers-color-scheme` for dark mode; severity badges (LOW amber, PASS green); `file:line` as inline code chips; `<strong>` for key facts/metrics and `<strong class="hl-red">` for breaking changes, failures, or blocking risks; the value card as a highlighted grid right under the banner; no external dependencies, single file.

## Severity definitions

| Level | Meaning | Blocking? |
|---|---|---|
| Critical / High | data loss, security, broken public contract (specs, SDK, config, CLI, protocol) | yes |
| Medium | clear bug or regression with a concrete fix path | usually |
| Low | maintainability / semantic wart | no — follow-up |

A finding that pre-exists on the base is reported as non-blocking context ("基线已有，非本次引入") unless the PR makes it worse.

## Guardrails

- The user's working tree may have uncommitted changes — never stash, reset, or check out over them; all verification goes through the Remote Dev-Studio Sandbox (when configured) or detached local worktrees.
- In Remote Sandbox Mode, always terminate the sandbox via `osb sandbox kill "$SBX_ID" -o json` when finished (or on error) unless the user asks to keep it; never pass `gh` auth or GitHub tokens into the sandbox; never echo or log `OPENSANDBOX_DEV_STUDIO_SANDBOX_APIKEY`; never run commands expected to exceed 60s in foreground streaming mode without `--background` and log file redirection.
- In Local Worktree Mode, remove every worktree created for the review (and its temp directory); verify with `git worktree list`.
- Only report facts established by code, tests, or tool output; separate evidence from inference, and list unrun checks.
- The review produces report files only — never mix unrelated changes into the same output.
