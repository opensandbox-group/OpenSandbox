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

import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile
import unittest


ENV_DIR = Path(__file__).resolve().parents[1]
ENV_SH = ENV_DIR / "integration-env.sh"
SANDBOX_SH = ENV_DIR / "verify" / "sandbox.sh"


def shell_function(name, path=ENV_SH):
    match = re.search(rf"^{name}\(\) [({{].*?^[)}}]", path.read_text(), re.MULTILINE | re.DOTALL)
    if match is None:
        raise AssertionError(f"Missing shell function: {name}")
    return match.group(0)


STUBS = r'''
log() { printf '%s\n' "$*" >&2; }
pass() { printf '%s\n' "$*"; }
kubectl() {
    printf '%s\n' "$*" >> "$CALLS"
    case "$*" in
        *" get sandbox "*)
            [[ "${UID_MISSING:-0}" == 0 ]] || return 1
            case "$*" in
                *" get sandbox source "*) printf 'uid-source' ;;
                *) printf 'uid-restored' ;;
            esac ;;
        *" -c fastlet "*)
            [[ "${LOGS_ERROR:-0}" == 0 ]] || return 1
            cat "$FIXTURE" ;;
        *" -c egress "*) printf 'SET_BINDING applied\n' ;;
        *"deploy/opensandbox-server"*) printf 'fsb create served\n' ;;
        *"deploy/fast-sandbox-controller"*) printf 'fastpath sandbox created\n' ;;
    esac
}
'''

TIMINGS = '''2026-11-20T00:00:00Z [pod/fastlet-a/fastlet] "firecracker oci cli timing" sandboxID="uid-restored" output=<
    fsb-vm create timing: sandbox=uid-restored rootfsOnly=true layers=2 ublkdAcquire=12ms
 >
2026-11-20T00:00:01Z [pod/fastlet-a/fastlet] "firecracker oci prepare timing" sandboxID="uid-restored" attachCLI="20ms"
2026-11-20T00:00:02Z [pod/fastlet-a/fastlet] "firecracker sandbox created" sandboxID="uid-restored" rootfsOnly=true boot="100ms"
2026-11-20T00:00:03Z [pod/fastlet-a/fastlet] fastlet create timing sandbox=uid-restored total=200ms
2026-11-20T00:00:04Z [pod/fastlet-a/fastlet] fastlet action invoke sandbox=uid-restored
2026-11-20T00:00:05Z [pod/fastlet-b/fastlet] "firecracker sandbox created" sandboxID="uid-source" rootfsOnly=false
2026-11-20T00:00:06Z [pod/fastlet-b/fastlet] "firecracker sandbox created" sandboxID="unrelated"
2026-11-20T00:00:07Z [pod/fastlet-a/fastlet] noisy unrelated event sandbox=uid-restored
2026-11-20T00:00:08Z [pod/fastlet-a/fastlet] "fastlet action exec failed" sandboxUID="uid-restored" handler="runtime-init" op="apply" hook="sandbox.data-plane-ready" attempt=1 durationMs=17 outcome="error"
2026-11-20T00:00:09Z [pod/fastlet-a/fastlet] "fastlet action exec retryable failure" sandboxUID="uid-restored" handler="runtime-init" op="apply" hook="sandbox.data-plane-ready" attempt=2 durationMs=19 outcome="error"
2026-11-20T00:00:10Z [pod/fastlet-a/fastlet] "fastlet action exec completed" sandboxUID="uid-restored" handler="runtime-init" op="apply" hook="sandbox.data-plane-ready" attempt=3 exitCode=0 durationMs=23 outcome="success"
2026-11-20T00:00:11Z [pod/fastlet-b/fastlet] "fastlet action exec completed" sandboxUID="uid-source" handler="runtime-init" durationMs=99
2026-11-20T00:00:12Z [pod/fastlet-a/fastlet] "fastlet action exec starting" sandboxUID="uid-restored" handler="runtime-init" argv=[diagnostic-only]
2026-11-20T00:00:13Z [pod/fastlet-a/fastlet] "fastlet action exec finished" sandboxUID="uid-restored" handler="runtime-init" attempts=3 totalDurationMs=211 preparationDurationMs=1 execDurationMs=59 backoffDurationMs=150 outcome="success"
2026-11-20T00:00:14Z [pod/fastlet-b/fastlet] "fastlet action exec finished" sandboxUID="uid-source" handler="runtime-init" attempts=1 totalDurationMs=100 preparationDurationMs=1 execDurationMs=99 backoffDurationMs=0 outcome="success"
'''


class LatencyEvidenceTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix="latency-evidence-test-")
        self.addCleanup(self.tmp.cleanup)
        self.work = Path(self.tmp.name)
        self.logs = self.work / "logs"
        self.logs.mkdir()
        self.calls = self.work / "calls"
        self.calls.touch()
        self.fixture = self.work / "fixture"
        self.fixture.write_text(TIMINGS)

    def run_shell(self, body, definitions="", **overrides):
        env = dict(os.environ, WORK=str(self.work), LOGS_DIR=str(self.logs),
                   CALLS=str(self.calls), FIXTURE=str(self.fixture),
                   RESOURCE_NS="opensandbox-dataplane", OSB_NS="opensandbox",
                   NS="opensandbox-system", **overrides)
        return subprocess.run(
            ["bash", "-c", "set -eEuo pipefail\n" + shell_function("dump_latency_evidence")
             + "\n" + STUBS + definitions + "\n" + body],
            env=env, capture_output=True, text=True, timeout=15,
        )

    def test_standalone_collector_matches_entrypoint(self):
        self.assertEqual(shell_function("dump_latency_evidence"),
                         shell_function("dump_latency_evidence", SANDBOX_SH))

    def test_pause_and_resume_timing_excludes_probes(self):
        definitions = r'''
TEMPLATE_ID=template
GEN_DIR="$WORK"
clock=0
now_ms() { printf '%d' "$((clock * 1000000))"; }
osb_api() {
    case "$1 $2" in
        "sandbox create") printf '{"id":"example"}' ;;
        "sandbox pause") echo pause >> "$CALLS"; clock=$((clock + 20)) ;;
        "sandbox resume") clock=$((clock + 30)) ;;
    esac
}
wait_for() {
    case "$3" in
        sandbox_paused) clock=$((clock + 4)) ;;
        sandbox_running) clock=$((clock + 5)) ;;
    esac
}
runtime_auth_verify() { clock=$((clock + 100)); }
execd_ping_ok() { clock=$((clock + 200)); return 1; }
runtime_token() { echo token; }
runtime_state_seed() { echo session; }
runtime_state_verify() { :; }
prune_artifact_store() { :; }
kubectl_get() { echo uid; }
server_api() { :; }
pause_bundle_revision() { wc -l < "$CALLS"; }
'''
        for path in (ENV_SH, ENV_DIR / "verify" / "pause-resume.sh"):
            with self.subTest(path=path):
                stage = shell_function("pause_resume_verify", path)
                proc = self.run_shell("pause_resume_verify", definitions + stage)
                self.assertEqual(proc.returncode, 0, proc.stderr)
                self.assertIn("create->Running 5ms", proc.stderr)
                self.assertIn("pause->Paused (resumable) 24ms", proc.stderr)
                self.assertIn("resume->Running (checkpoint restored) 35ms", proc.stderr)
                if path == ENV_SH:
                    self.assertIn("pause->Paused 24ms, resume->Running 35ms", proc.stdout)

    def test_scoped_logs_include_cli_details_and_exclude_other_sandboxes(self):
        proc = self.run_shell('dump_latency_evidence restored "rootfs-only overlaybd cold boot"')
        self.assertEqual(proc.returncode, 0, proc.stderr)
        for text in ("ublkdAcquire=12ms", 'attachCLI="20ms"', 'boot="100ms"',
                     "fastlet create timing", "fastlet action invoke", "uid=uid-restored"):
            self.assertIn(text, proc.stdout)
        for text in ("uid-source", "unrelated", "SET_BINDING applied", "fsb create served"):
            self.assertNotIn(text, proc.stdout)
        self.assertIn("::group::Latency evidence: rootfs-only overlaybd cold boot", proc.stdout)
        self.assertTrue(proc.stdout.endswith("::endgroup::\n"))
        calls = self.calls.read_text()
        for arg in ("get sandbox restored", "{.metadata.uid}", "-c fastlet", "--timestamps",
                    "--prefix", "--tail=-1", "--request-timeout=15s"):
            self.assertIn(arg, calls)
        evidence = list(self.logs.glob("latency-evidence-*"))
        self.assertEqual(len(evidence), 1)
        self.assertIn(evidence[0].read_text(), proc.stdout)

    def test_exec_attempt_timings_are_collected_without_starting_arguments(self):
        for scope in ("restored", ""):
            with self.subTest(scope=scope):
                proc = self.run_shell(f"dump_latency_evidence {scope}")
                self.assertEqual(proc.returncode, 0, proc.stderr)
                for text in ('"fastlet action exec failed"', '"fastlet action exec retryable failure"',
                             '"fastlet action exec completed"', 'handler="runtime-init"',
                             'hook="sandbox.data-plane-ready"', "attempt=1 durationMs=17",
                             "attempt=2 durationMs=19", "attempt=3 exitCode=0 durationMs=23",
                             '"fastlet action exec finished"', "attempts=3 totalDurationMs=211",
                             "preparationDurationMs=1 execDurationMs=59 backoffDurationMs=150"):
                    self.assertIn(text, proc.stdout)
                self.assertNotIn("fastlet action exec starting", proc.stdout)
                self.assertNotIn("diagnostic-only", proc.stdout)
                self.assertEqual("durationMs=99" in proc.stdout, not scope)
                self.assertEqual("execDurationMs=99" in proc.stdout, not scope)

    def test_default_collection_keeps_other_components(self):
        proc = self.run_shell("dump_latency_evidence")
        self.assertEqual(proc.returncode, 0, proc.stderr)
        for text in ("uid-source", "uid-restored", "SET_BINDING applied", "fsb create served",
                     "fastpath sandbox created"):
            self.assertIn(text, proc.stdout)
        self.assertIn("--tail=3000", self.calls.read_text())
        self.assertNotIn("get sandbox", self.calls.read_text())

    def test_missing_uid_does_not_print_unscoped_logs(self):
        proc = self.run_shell("dump_latency_evidence restored", UID_MISSING="1")
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertIn("WARNING: cannot resolve Sandbox CR UID", proc.stdout)
        self.assertNotIn(" logs ", self.calls.read_text())

    def test_missing_logs_and_empty_matches_are_nonfatal(self):
        for logs_error in ("0", "1"):
            with self.subTest(logs_error=logs_error):
                self.fixture.write_text("no timing entries\n")
                proc = self.run_shell("dump_latency_evidence restored; printf 'continued\\n'",
                                      LOGS_ERROR=logs_error)
                self.assertEqual(proc.returncode, 0, proc.stderr)
                self.assertIn("WARNING: fastlet timing logs unavailable or no matching entries", proc.stdout)
                self.assertIn("continued", proc.stdout)

    def test_repeated_collection_preserves_both_files(self):
        proc = self.run_shell("dump_latency_evidence restored; dump_latency_evidence restored")
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(len(list(self.logs.glob("latency-evidence-*"))), 2)

    def test_collection_preserves_callers_error_trap(self):
        proc = self.run_shell("trap 'exit 37' ERR; dump_latency_evidence restored; false",
                              LOGS_ERROR="1")
        self.assertEqual(proc.returncode, 37, proc.stderr)
        self.assertEqual(proc.stdout.count("::group::"), 1)
        self.assertIn("WARNING: fastlet timing logs unavailable", proc.stdout)

    @unittest.skipUnless(shutil.which("jq"), "jq is required for the rootfs-only verifier")
    def test_rootfs_success_and_failure_wiring(self):
        failure_hook = shell_function("failure_dump").split("\n\t{", 1)[0] + "\n}"
        definitions = "\n".join(shell_function(name) for name in (
            "rootfs_only_verify", "rootfs_only_lane", "fail", "on_error"))
        definitions += "\n" + failure_hook + r'''
TEMPLATE_ID=native-template
OCI_TEMPLATE_ID=overlaybd-template
XFS_MOUNT_POINT=/unused
SERVER_URL=http://unused
SERVER_API_KEY=unused
AUTO_CLEAN=0
ACTION=test
STAGE_CUR_LABEL=rootfs-only
: "${BASHPID:=$$}"
ENV_PID="$BASHPID"
now_ms() { printf '0'; }
sleep() { :; }
findmnt() { printf 'xfs'; }
curl() { printf '{"id":"snapshot","status":{"state":"Creating"},"mode":"rootfsOnly"}'; }
rootfs_only_wait_ready() { :; }
kubectl_get() {
    case "$*" in
        *checkpoint.manifestRef*)
            local count=0
            [[ -f "$CALLS.ckpt" ]] && count="$(cat "$CALLS.ckpt")"
            count=$((count + 1))
            printf '%s' "$count" > "$CALLS.ckpt"
            if (( count <= ${PROVISIONAL_READS:-0} )); then
                printf 'oci-provisional://pod-a/registry.local/sandbox/templates:snap-1'
            elif [[ "$LANE" == native ]]; then
                printf 's3://snapshot'
            else
                printf 'oci://snapshot'
            fi ;;
        *manifestRef*) [[ "$LANE" == native ]] && printf 's3://snapshot' || printf 'oci://snapshot' ;;
        *spec.resources.limits.memory*) printf '768Mi' ;;
        *spec.resources.limits.cpu*) printf '2' ;;
        *) printf 'RootfsOnly' ;;
    esac
}
osb_api() {
    printf 'osb %s\n' "$*" >> "$CALLS"
    case "$*" in
        "sandbox create --snapshot-id"*) printf '{"id":"restored"}' ;;
        "sandbox create"*) printf '{"id":"source"}' ;;
        "sandbox pause"*) printf 'PAUSE\n' ;;
    esac
}
server_api() {
    [[ "$1 $2" == "POST /sandboxes" ]] || return 1
    if jq -e 'has("templateId")' <<<"$3" >/dev/null; then
        jq -e '.extensions["bootstrap.execd.runtime-init"] == "enable" and .env == {FSB_RUNTIME_KEEP:"inherited",FSB_RUNTIME_CHANGE:"source"}' <<<"$3" >/dev/null || return 1
        printf '{"id":"source"}'
    else
        jq -e '.snapshotId == "snapshot" and .resourceLimits == {"memory":"768Mi"} and .extensions["bootstrap.execd.runtime-init"] == "enable" and .env == {FSB_RUNTIME_CHANGE:"restored",FSB_RUNTIME_ADD:"added"}' <<<"$3" >/dev/null || return 1
        printf '%s\n' "memory-only restore" >> "$CALLS"
        printf '{"id":"restored"}'
    fi
}
runtime_token() { printf '%s-token' "$VERIFY_ID"; }
runtime_auth_verify() { printf 'auth %s %s\n' "$VERIFY_ID" "$*" >> "$CALLS"; }
runtime_env_verify() { printf 'env %s %s\n' "$VERIFY_ID" "$*" >> "$CALLS"; }
runtime_state_seed() { printf '%s-session' "$VERIFY_ID"; }
runtime_state_verify() { printf 'state %s %s\n' "$VERIFY_ID" "$*" >> "$CALLS"; }
ra_leaf_read() { [[ "$2" == cpu.max ]] && printf '200000 100000'; }
ra_template_up() { [[ "$*" == "2 1Gi" ]] || return 1; RA_TEMPLATE_ID=shaped-template; }
guest_out() { [[ "$VERIFY_ID" == source ]]; }
guest_value() {
    [[ "$VERIFY_ID" == restored ]] || return 1
    case "$1" in MARKER) printf 'source';; KIB) printf '750000';; esac
}
execd_ping_ok() { return 1; }
wait_for_execd_ping_fast() {
    if [[ "$2" == "${FAIL_AT:-}" ]]; then
        if [[ "${FAIL_MODE:-explicit}" == explicit ]]; then
            fail 'forced verification failure'
        fi
        return 23
    fi
}
wait_for() {
    if [[ "$1" == "${FAIL_AT:-}" ]]; then
        if [[ "${FAIL_MODE:-explicit}" == explicit ]]; then
            fail 'forced verification failure'
        fi
        return 23
    fi
}
trap 'on_error test' ERR
'''
        scenarios = (
            ("native", "", "explicit", "0", 0),
            ("overlaybd", "", "explicit", "0", 0),
            ("overlaybd", "rootfs-only source sandbox Running", "explicit", "0", 1),
            ("overlaybd", "cold-booted sandbox execd /ping 200 (guest-init restarted execd)", "explicit", "0", 1),
            ("overlaybd", "cold-booted sandbox Running", "explicit", "0", 1),
            ("overlaybd", "cold-booted sandbox Running", "error", "0", 23),
            ("overlaybd", "cold-booted sandbox Running", "explicit", "1", 1),
        )
        for lane, fail_at, fail_mode, logs_error, expected in scenarios:
            with self.subTest(lane=lane, fail_at=fail_at, fail_mode=fail_mode, logs_error=logs_error):
                self.calls.write_text("")
                proc = self.run_shell('rootfs_only_verify "$LANE-template"; failure_dump outside',
                                      definitions, LANE=lane, FAIL_AT=fail_at, FAIL_MODE=fail_mode,
                                      LOGS_ERROR=logs_error, POOL_MODE="resource-aware")
                self.assertEqual(proc.returncode, expected, proc.stdout + proc.stderr)
                self.assertEqual(proc.stdout.count("::group::"), 1, proc.stdout)
                if fail_at:
                    self.assertIn(f"rootfs-only {lane} (failure)", proc.stdout)
                    sandbox_id = "source" if "source" in fail_at else "restored"
                    self.assertIn(f"sandbox={sandbox_id} uid=uid-{sandbox_id}", proc.stdout)
                    self.assertNotIn("sandbox pause", self.calls.read_text())
                else:
                    self.assertIn(f"rootfs-only {lane} cold boot", proc.stdout)
                    calls = self.calls.read_text()
                    if lane == "native":
                        self.assertIn("memory-only restore", calls)
                    else:
                        self.assertIn(
                            "sandbox create --snapshot-id snapshot --timeout 1h "
                            "--extension bootstrap.execd.runtime-init=enable "
                            "--env FSB_RUNTIME_CHANGE=restored --env FSB_RUNTIME_ADD=added "
                            "--inherit-snapshot-resources",
                            calls,
                        )
                    self.assertIn("env source source ", calls)
                    self.assertEqual(calls.count("env restored restored added"), 2)
                    self.assertIn("auth source source-token", calls)
                    self.assertEqual(calls.count("auth restored restored-token source-token"), 2)
                    self.assertIn("state restored source rootfsOnly", calls)
                    self.assertIn("state restored restored full restored-session", calls)
                    self.assertLess(calls.index("get sandbox restored"), calls.index("sandbox pause"))
                    self.assertLess(calls.index("get sandbox restored"), calls.index("sandbox kill"))

        for provisional_reads, expected in ((2, 0), (999, 1)):
            with self.subTest(provisional_reads=provisional_reads):
                self.calls.write_text("")
                ckpt_counter = Path(f"{self.calls}.ckpt")
                if ckpt_counter.exists():
                    ckpt_counter.unlink()
                proc = self.run_shell(
                    'rootfs_only_verify "overlaybd-template"; failure_dump outside',
                    definitions,
                    LANE="overlaybd",
                    FAIL_AT="",
                    FAIL_MODE="explicit",
                    LOGS_ERROR="0",
                    POOL_MODE="resource-aware",
                    PROVISIONAL_READS=str(provisional_reads),
                )
                self.assertEqual(proc.returncode, expected, proc.stdout + proc.stderr)
                if expected == 0:
                    self.assertEqual(ckpt_counter.read_text(), "3")
                    self.assertIn("pause on the cold-booted descendant: full checkpoint durable", proc.stdout)
                else:
                    self.assertIn("recorded no durable checkpoint (manifestRef: oci-provisional://", proc.stderr)

    @unittest.skipUnless(shutil.which("jq"), "jq is required for the P2P verifier")
    def test_preheat_counts_wire_bytes_for_coalesced_reads(self):
        definitions = r'''
RUSTFS_BUCKET=images
TEMPLATE_ID=test
fail() { echo "$*" >&2; exit 1; }
osb_api() { echo '{"status":{"manifest_ref":"s3://images/publish/manifest.json"}}'; }
rc() {
    case "$3" in
        */rootfs.ext4) echo '{"size_bytes":4294967296}' ;;
        */memory.snap) echo '{"size_bytes":536870912}' ;;
        */vmstate.snap) echo '{"size_bytes":15271}' ;;
    esac
}
runtime_pods() { echo "$PODS"; }
kubectl() {
    if [[ "$4" == a ]]; then
        echo 'dart_block_source_total{source="origin"} 1209'
        echo "dart_bytes_total{direction=\"origin_in\"} $FIRST"
    else
        echo 'dart_block_source_total{source="origin"} 815'
        echo "dart_bytes_total{direction=\"origin_in\"} $SECOND"
    fi
    echo 'dart_bytes_total{direction="client"} 4831853479'
    echo "dart_bytes_total{direction=\"peer_in\"} $PEER"
}
'''
        definitions += shell_function("dart_byte_counters") + "\n" + shell_function("p2p_evidence")
        for pods, first, second, peer, error in (
            ("a", "4831853479", "", "0", None),
            ("a b", "2684369831", "2147483648", "2147483648", None),
            ("a b", "4831853479", "4831853479", "0", "origin amplified"),
            ("a b", "2684369831", "2147483647", "2147483648", "cluster origin"),
            ("a b", "2684369831", "2147483648", "0", "no peer traffic"),
            ("a b", "4831853479", "", "2147483648", "missing DART transfer counters"),
        ):
            with self.subTest(pods=pods, second=second, peer=peer):
                proc = self.run_shell("p2p_evidence preheat", definitions, PODS=pods,
                                      FIRST=first, SECOND=second, PEER=peer)
                if error:
                    self.assertNotEqual(proc.returncode, 0)
                    self.assertIn(error, proc.stderr)
                else:
                    self.assertEqual(proc.returncode, 0, proc.stderr)
                    self.assertIn("origin=4831853479/4831853479 bytes", proc.stdout)


if __name__ == "__main__":
    unittest.main()
