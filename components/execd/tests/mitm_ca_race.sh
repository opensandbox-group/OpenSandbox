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

# Regression tests for the mitm CA wait hardening: a pre-existing export may
# be stale from a previous egress generation (issue #1370); only an export
# seen appearing, or one that survives a full stabilization window, may be
# trusted.

set -euo pipefail

ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
BOOTSTRAP="$ROOT_DIR/bootstrap.sh"
TESTDIR="$(mktemp -d)"
trap 'rm -rf "$TESTDIR"' EXIT

mkdir -p "$TESTDIR"

extract_function() {
  file="$1"
  name="$2"
  awk '
    /^'"$name"'\(\) \{/ { capture = 1 }
    capture { print }
    capture && /^}/ { exit }
  ' "$file"
}

extract_function "$BOOTSTRAP" _ca_fingerprint > "$TESTDIR/fingerprint.sh"
extract_function "$BOOTSTRAP" wait_for_trustworthy_mitm_ca > "$TESTDIR/wait.sh"
cat "$TESTDIR/fingerprint.sh" "$TESTDIR/wait.sh" > "$TESTDIR/helpers.sh"
# shellcheck source=/dev/null
. "$TESTDIR/helpers.sh"

CA_OLD="$TESTDIR/ca-stale.pem"
CA_NEW="$TESTDIR/ca-fresh.pem"
printf '%s\n' 'certificate-generation-old' > "$CA_OLD"
printf '%s\n' 'certificate-generation-new' > "$CA_NEW"

export MITM_CA_POLL_INTERVAL=0.1

fail() {
  echo "FAIL: $1" >&2
  exit 1
}

now_s() {
  date +%s
}

# run_wait <target> <stabilize> <timeout>: sets WAIT_STATUS and WAIT_ELAPSED
# in the current shell — do not call via command substitution.
run_wait() {
  target="$1"
  stabilize="$2"
  timeout="$3"
  start="$(now_s)"
  set +e
  MITM_CA_STABILIZE_WINDOW="$stabilize" MITM_CA_WAIT_TIMEOUT="$timeout" \
    wait_for_trustworthy_mitm_ca "$target"
  WAIT_STATUS=$?
  set -e
  WAIT_ELAPSED=$(( $(now_s) - start ))
}

# 1) Absent at start, appears mid-poll: trusted immediately, no stabilize wait.
target="$TESTDIR/case1.pem"
{ sleep 1; cp "$CA_NEW" "$target"; } &
writer=$!
run_wait "$target" 30 15
elapsed="$WAIT_ELAPSED"
wait "$writer" || true
[ "$WAIT_STATUS" -eq 0 ] || fail "case 1: wait returned $WAIT_STATUS"
grep -q 'certificate-generation-new' "$target" || fail "case 1: wrong CA content"
[ "$elapsed" -le 5 ] || fail "case 1: took ${elapsed}s, mid-poll appearance should be trusted immediately"
echo "PASS: case 1 mid-poll appearance trusted immediately (${elapsed}s)"

# 2) Stale file present, egress purges then re-exports: must detect the purge
#    and trust the fresh export well before the stabilization window fires.
target="$TESTDIR/case2.pem"
cp "$CA_OLD" "$target"
{ sleep 1; rm -f "$target"; sleep 1; cp "$CA_NEW" "$target"; } &
writer=$!
run_wait "$target" 30 20
elapsed="$WAIT_ELAPSED"
wait "$writer" || true
[ "$WAIT_STATUS" -eq 0 ] || fail "case 2: wait returned $WAIT_STATUS"
grep -q 'certificate-generation-new' "$target" || fail "case 2: wrong CA content"
[ "$elapsed" -lt 30 ] || fail "case 2: took ${elapsed}s, purge detection failed (window expired)"
[ "$elapsed" -le 6 ] || fail "case 2: took ${elapsed}s, purge detected too late"
echo "PASS: case 2 purge-then-export detected, fresh CA trusted (${elapsed}s)"

# 3) Stale file present, never replaced: trusted only after the full window.
target="$TESTDIR/case3.pem"
cp "$CA_OLD" "$target"
run_wait "$target" 2 15
elapsed="$WAIT_ELAPSED"
[ "$WAIT_STATUS" -eq 0 ] || fail "case 3: wait returned $WAIT_STATUS"
grep -q 'certificate-generation-old' "$target" || fail "case 3: file must stay untouched"
[ "$elapsed" -ge 2 ] || fail "case 3: trusted after ${elapsed}s, stabilization window not honored"
echo "PASS: case 3 unchanged pre-existing CA trusted after stabilization window (${elapsed}s)"

# 4) Stale file replaced in place (no purge): replacement trusted immediately.
target="$TESTDIR/case4.pem"
cp "$CA_OLD" "$target"
{ sleep 1; cp "$CA_NEW" "$target"; } &
writer=$!
run_wait "$target" 30 15
elapsed="$WAIT_ELAPSED"
wait "$writer" || true
[ "$WAIT_STATUS" -eq 0 ] || fail "case 4: wait returned $WAIT_STATUS"
grep -q 'certificate-generation-new' "$target" || fail "case 4: wrong CA content"
[ "$elapsed" -lt 30 ] || fail "case 4: took ${elapsed}s, in-place replacement not detected"
echo "PASS: case 4 in-place replacement detected (${elapsed}s)"

# 5) File never appears: timeout must be honored and reported as failure.
target="$TESTDIR/case5.pem"
run_wait "$target" 1 1
elapsed="$WAIT_ELAPSED"
[ "$WAIT_STATUS" -eq 1 ] || fail "case 5: timeout must return 1, got $WAIT_STATUS"
[ ! -e "$target" ] || fail "case 5: target must stay absent"
echo "PASS: case 5 timeout honored (${elapsed}s)"

# 6) Mitm CA wait must set MITM_CA_WAIT_SECONDS for the readiness log line.
target="$TESTDIR/case6.pem"
cp "$CA_NEW" "$target"
MITM_CA_STABILIZE_WINDOW=1 MITM_CA_WAIT_TIMEOUT=10 \
  wait_for_trustworthy_mitm_ca "$target" || fail "case 6: wait failed"
[ "${MITM_CA_WAIT_SECONDS:-}" -ge 0 ] || fail "case 6: MITM_CA_WAIT_SECONDS not set"
echo "PASS: case 6 MITM_CA_WAIT_SECONDS=${MITM_CA_WAIT_SECONDS}s exported"

# 7) MITM_CA_STABILIZE_WINDOW=0 trusts a pre-existing CA immediately without
#    even a single poll sleep (statically baked VM CA fast path).
target="$TESTDIR/case7.pem"
cp "$CA_OLD" "$target"
MITM_CA_POLL_INTERVAL=5 run_wait "$target" 0 15
elapsed="$WAIT_ELAPSED"
[ "$WAIT_STATUS" -eq 0 ] || fail "case 7: wait returned $WAIT_STATUS"
[ "$elapsed" -le 1 ] || fail "case 7: took ${elapsed}s, MITM_CA_STABILIZE_WINDOW=0 must not sleep before trusting"
echo "PASS: case 7 MITM_CA_STABILIZE_WINDOW=0 trusted pre-existing CA immediately (${elapsed}s)"

# 8) MITM_CA_STABILIZE_WINDOW=0 still waits when the file is absent at start.
target="$TESTDIR/case8.pem"
{ sleep 1; cp "$CA_NEW" "$target"; } &
writer=$!
run_wait "$target" 0 15
elapsed="$WAIT_ELAPSED"
wait "$writer" || true
[ "$WAIT_STATUS" -eq 0 ] || fail "case 8: wait returned $WAIT_STATUS"
grep -q 'certificate-generation-new' "$target" || fail "case 8: wrong CA content"
[ "$elapsed" -le 4 ] || fail "case 8: took ${elapsed}s"
echo "PASS: case 8 MITM_CA_STABILIZE_WINDOW=0 waits for absent CA then trusts immediately (${elapsed}s)"

# 9) Wait observability: logs start line immediately and periodic 30s progress while polling.
target="$TESTDIR/case9.pem"
progress_log="$TESTDIR/case9.log"
clock_file="$TESTDIR/case9.clock"
printf '0\n' > "$clock_file"
set +e
(
  date() {
    if [ "${1:-}" = "+%s" ]; then
      _t="$(cat "$clock_file")"
      printf '%s\n' "$_t"
      printf '%s\n' "$((_t + 20))" > "$clock_file"
    else
      command date "$@"
    fi
  }
  MITM_CA_STABILIZE_WINDOW=1 MITM_CA_WAIT_TIMEOUT=60 \
    wait_for_trustworthy_mitm_ca "$target"
) > "$progress_log" 2>&1
status9=$?
set -e
[ "$status9" -eq 1 ] || fail "case 9: expected timeout status 1, got $status9"
grep -q "waiting for egress mitm CA at $target (timeout=60s)..." "$progress_log" \
  || fail "case 9: missing initial wait log"
grep -q "still waiting for egress mitm CA at $target (40s/60s elapsed)..." "$progress_log" \
  || fail "case 9: missing periodic progress log"
echo "PASS: case 9 logs wait start and periodic progress"

# 10) Terminal egress failure marker published mid-wait aborts immediately (status 2)
#     and records MITM_CA_EGRESS_FAILED_REASON instead of waiting for timeout.
vol10="$TESTDIR/vol10"
mkdir -p "$vol10/state"
target="$vol10/mitmproxy-ca-cert.pem"
fail_log="$TESTDIR/case10.log"
{ sleep 1; printf '%s\n' 'failed to load initial egress policy: invalid target' > "$vol10/state/egress.failed"; } &
writer=$!
start="$(now_s)"
set +e
MITM_CA_STABILIZE_WINDOW=15 MITM_CA_WAIT_TIMEOUT=30 \
  wait_for_trustworthy_mitm_ca "$target" > "$fail_log" 2>&1
status10=$?
set -e
elapsed=$(( $(now_s) - start ))
wait "$writer" || true
[ "$status10" -eq 2 ] || fail "case 10: expected egress-failed status 2, got $status10"
[ "$elapsed" -le 5 ] || fail "case 10: took ${elapsed}s, should abort immediately on egress.failed"
[ "$MITM_CA_EGRESS_FAILED_REASON" = "failed to load initial egress policy: invalid target" ] \
  || fail "case 10: unexpected reason '$MITM_CA_EGRESS_FAILED_REASON'"
grep -q 'aborting mitm CA wait.*failed to load initial egress policy: invalid target' "$fail_log" \
  || fail "case 10: failure reason not logged"
echo "PASS: case 10 egress.failed mid-wait aborts immediately (${elapsed}s)"

# 11) Reused runtime volume race: stale egress.failed present at poll start,
#     cleared by replacement egress at t=1s, followed by fresh CA export at t=2s.
#     Must NOT falsely abort on the stale marker; must trust the replacement CA.
vol11="$TESTDIR/vol11"
mkdir -p "$vol11/state"
printf '%s\n' 'stale failure from previous generation' > "$vol11/state/egress.failed"
target="$vol11/mitmproxy-ca-cert.pem"
{ sleep 1; rm -f "$vol11/state/egress.failed"; sleep 1; cp "$CA_NEW" "$target"; } &
writer=$!
start="$(now_s)"
set +e
MITM_CA_STABILIZE_WINDOW=15 MITM_CA_WAIT_TIMEOUT=20 \
  wait_for_trustworthy_mitm_ca "$target" > "$TESTDIR/case11.log" 2>&1
status11=$?
set -e
elapsed=$(( $(now_s) - start ))
wait "$writer" || true
[ "$status11" -eq 0 ] || fail "case 11: stale egress.failed caused false abort (status $status11)"
grep -q 'certificate-generation-new' "$target" || fail "case 11: wrong CA content"
[ "$elapsed" -le 6 ] || fail "case 11: took ${elapsed}s, replacement CA should be trusted promptly"
echo "PASS: case 11 stale egress.failed purged by replacement egress waits for fresh CA (${elapsed}s)"

# 12) Pre-existing egress.failed never purged aborts after stabilization window
#     (and immediately when MITM_CA_STABILIZE_WINDOW=0).
vol12="$TESTDIR/vol12"
mkdir -p "$vol12/state"
printf '%s\n' 'egress: crashloop budget exceeded (10 attempts in 5m0s; last exit code 1)' > "$vol12/state/egress.failed"
target="$vol12/mitmproxy-ca-cert.pem"
start="$(now_s)"
set +e
MITM_CA_STABILIZE_WINDOW=2 MITM_CA_WAIT_TIMEOUT=20 \
  wait_for_trustworthy_mitm_ca "$target" > "$TESTDIR/case12a.log" 2>&1
status12a=$?
set -e
elapsed12a=$(( $(now_s) - start ))
[ "$status12a" -eq 2 ] || fail "case 12a: expected status 2, got $status12a"
[ "$elapsed12a" -ge 2 ] || fail "case 12a: aborted after ${elapsed12a}s before stabilization window"
[ "$elapsed12a" -lt 10 ] || fail "case 12a: took ${elapsed12a}s, should abort right after 2s window"

start="$(now_s)"
set +e
MITM_CA_POLL_INTERVAL=5 MITM_CA_STABILIZE_WINDOW=0 MITM_CA_WAIT_TIMEOUT=30 \
  wait_for_trustworthy_mitm_ca "$target" > "$TESTDIR/case12b.log" 2>&1
status12b=$?
set -e
elapsed12b=$(( $(now_s) - start ))
[ "$status12b" -eq 2 ] || fail "case 12b: expected status 2, got $status12b"
[ "$elapsed12b" -le 1 ] || fail "case 12b: took ${elapsed12b}s, window=0 must abort immediately"
echo "PASS: case 12 unpurged pre-existing egress.failed honors stabilization window (${elapsed12a}s / ${elapsed12b}s)"

echo "PASS: mitm CA race hardening behaves correctly in all 12 scenarios"
