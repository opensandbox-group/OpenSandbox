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

"""Local tests for the OSEP-0023 credential-bound integration wiring.

Everything runs against disposable fixtures: most real shell functions are
sourced into a bash >= 4 subprocess with external writers (kubectl, docker,
osb) replaced by recording stubs or the stateful fake boundary in
cbv_fake_backend.py; the shell verdicts also run on real guest client
output from the loopback TLS fixture in test_credential_bound_helpers.py.
RuntimeHelpersTest extracts six complete functions for Bash 3 execution;
it does not source or validate the guarded scripts as a whole.
Nothing here proves the KVM behavior; that evidence comes only from the
integration workflow.
"""

import json
import os
import re
import shlex
import shutil
import subprocess
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
# The loopback TLS fixture lives in the sibling helper test module; keep it
# importable when this file is run from elsewhere (runpy, direct execution).
sys.path.insert(0, HERE)
from test_credential_bound_helpers import OriginFixture, der_sha256, make_pki  # noqa: E402
ENV_DIR = os.path.dirname(HERE)
REPO = os.path.dirname(os.path.dirname(ENV_DIR))
ENV_SH = os.path.join(ENV_DIR, "integration-env.sh")
LIB_SH = os.path.join(ENV_DIR, "lib.sh")
VAULT_SH = os.path.join(ENV_DIR, "verify", "vault.sh")
FAKE_PY = os.path.join(HERE, "cbv_fake_backend.py")
PROFILES = ("firecracker-egress-pool", "firecracker-egress-resource-aware-pool")
# Pre-change baseline for the byte-for-byte golden comparisons (override with
# CBV_GOLDEN_BASE; the golden tests skip when the commit is not available,
# e.g. in a shallow clone). Bump in lockstep with CBV_GOLDEN_BASE in
# .github/workflows/fast-sandbox-test.yml whenever a stage-list change is
# intentional — WorkflowBaselineTest enforces the pairing.
GOLDEN_BASE = os.environ.get("CBV_GOLDEN_BASE", "02be68b5fde9c74d69f5ba69a2dbb97c76f23c06")


def find_bash():
    candidates = [os.environ.get("CBV_TEST_BASH"), shutil.which("bash"),
                  "/opt/homebrew/bin/bash", "/usr/local/bin/bash", "/bin/bash"]
    for path in candidates:
        if not path or not os.path.exists(path):
            continue
        out = subprocess.run([path, "-c", "echo ${BASH_VERSINFO[0]}"], capture_output=True, text=True)
        if out.returncode == 0 and out.stdout.strip().isdigit() and int(out.stdout.strip()) >= 4:
            return path
    return None


BASH = find_bash()
HAVE_JQ = shutil.which("jq") is not None
HAVE_OPENSSL = shutil.which("openssl") is not None

# Stubs shared by every sourced run: bash 3-safe clock, quiet logging, and
# recording replacements for anything that would touch a cluster or Docker.
COMMON_STUBS = r'''
now_ms() { echo 0; }
kubectl() { printf 'kubectl %s\n' "$*" >> "$CALLS"; return 1; }
docker() { printf 'docker %s\n' "$*" >> "$CALLS"; return 1; }
kind() { printf 'kind %s\n' "$*" >> "$CALLS"; return 1; }
helm() { printf 'helm %s\n' "$*" >> "$CALLS"; return 1; }
failure_dump() { :; }
'''


def git_available(commit):
    probe = subprocess.run(["git", "-C", REPO, "cat-file", "-e", commit + "^{commit}"],
                           capture_output=True)
    return probe.returncode == 0


def materialize_base(commit, dest):
    """Write the baseline env script + manifests it needs into dest."""
    paths = ["scripts/fast-sandbox-env/integration-env.sh",
             "manifests/third-party/fast-sandbox.commit"]
    paths += ["scripts/fast-sandbox-env/manifests/pool/%s.yaml" % p for p in PROFILES]
    for rel in paths:
        blob = subprocess.run(["git", "-C", REPO, "show", "%s:%s" % (commit, rel)],
                              capture_output=True, check=True).stdout
        out = os.path.join(dest, rel)
        os.makedirs(os.path.dirname(out), exist_ok=True)
        with open(out, "wb") as handle:
            handle.write(blob)
    return os.path.join(dest, "scripts/fast-sandbox-env/integration-env.sh")


@unittest.skipUnless(BASH, "bash >= 4 is required to source the env scripts")
class ShellCase(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.mkdtemp(prefix="cbv-test-")
        self.work = os.path.join(self.tmp, "work")
        os.makedirs(os.path.join(self.work, "logs"))
        self.calls = os.path.join(self.tmp, "calls.log")
        open(self.calls, "w").close()

    def tearDown(self):
        shutil.rmtree(self.tmp, ignore_errors=True)

    def env(self, **extra):
        env = {k: v for k, v in os.environ.items() if not k.startswith(("EGRESS_", "POOL_", "OCI_", "WARM_"))}
        env.update({"WORK": self.work, "CALLS": self.calls})
        env.update(extra)
        return env

    def bash(self, script, check=True, **env):
        proc = subprocess.run([BASH, "-c", script], capture_output=True, text=True, env=self.env(**env))
        if check and proc.returncode != 0:
            self.fail("bash failed rc=%d\nstdout:\n%s\nstderr:\n%s" % (proc.returncode, proc.stdout, proc.stderr))
        return proc

    def sourced(self, body, script=ENV_SH, check=True, **env):
        return self.bash('source "%s"\n%s\n%s' % (script, COMMON_STUBS, body), check=check, **env)

    def calls_made(self):
        with open(self.calls) as handle:
            return handle.read()


class ModeValidationTest(ShellCase):
    def test_unknown_mode_fails_before_any_action(self):
        stubs = os.path.join(self.tmp, "bin")
        os.makedirs(stubs)
        for tool in ("kubectl", "docker", "kind", "helm", "sudo", "go", "curl"):
            path = os.path.join(stubs, tool)
            with open(path, "w") as handle:
                handle.write('#!/bin/sh\necho "%s $*" >> "$CALLS"\nexit 1\n' % tool)
            os.chmod(path, 0o755)
        for action in ("up", "pool", "verify-native", "down"):
            proc = subprocess.run([BASH, ENV_SH, action], capture_output=True, text=True,
                                  env=self.env(EGRESS_INTERCEPTION_MODE="Credential-Bound",
                                               PATH=stubs + os.pathsep + os.environ["PATH"]))
            self.assertEqual(proc.returncode, 1, proc.stderr)
            self.assertIn("EGRESS_INTERCEPTION_MODE must be empty, all or credential-bound", proc.stderr)
            # no tool was called and main never ran (no run.log)
            self.assertEqual(self.calls_made(), "")
            self.assertFalse(os.path.exists(os.path.join(self.work, "run.log")))

    def test_unknown_mode_rejected_by_lib(self):
        proc = self.bash('source "%s"; echo loaded' % LIB_SH, check=False, EGRESS_INTERCEPTION_MODE="on")
        self.assertEqual(proc.returncode, 1)
        self.assertNotIn("loaded", proc.stdout)

    def test_known_modes_load(self):
        for mode in ("", "all", "credential-bound"):
            for script in (ENV_SH, LIB_SH):
                proc = self.bash('source "%s"; printf "%%s" "$EGRESS_INTERCEPTION_MODE"' % script,
                                 EGRESS_INTERCEPTION_MODE=mode)
                self.assertEqual(proc.stdout, mode)


RENDER = r'''
TEMPLATE_ID=tpl-1
render_pool
cat "$GEN_DIR/$POOL_PROFILE.yaml"
'''


def pool_mode_for(profile):
    return "legacy" if profile == "firecracker-egress-pool" else "resource-aware"


RUNTIME_INIT_HANDLER = '''  - name: runtime-init
    hooks: [sandbox.data-plane-ready]
    exec:
      timeoutSeconds: 15
      maxRetries: 10
      command:
      - /usr/bin/curl
      - -sS
      - --fail-with-body
      - --max-time
      - "10"
      - -X
      - POST
      - -H
      - "Content-Type: application/json"
      - --data-binary
      - "@-"
      - "http://{{.Attachment.Network.IP}}:44772/internal/init"
'''


class RenderPoolTest(ShellCase):
    def render(self, profile, mode, oci="1", warm="0", script=ENV_SH):
        return self.sourced(RENDER, script=script, EGRESS_INTERCEPTION_MODE=mode,
                            POOL_MODE=pool_mode_for(profile), OCI_STACK=oci, WARM_IMAGES=warm).stdout

    def test_empty_mode_renders_no_switch(self):
        for profile in PROFILES:
            for oci in ("0", "1"):
                out = self.render(profile, "", oci=oci)
                self.assertNotIn("FSB_INTERCEPTION", out)
                self.assertNotIn("@EGRESS_INTERCEPTION_ENV@", out)

    @unittest.skipUnless(git_available(GOLDEN_BASE), "golden baseline commit not available")
    def test_empty_mode_only_adds_runtime_init_to_baseline(self):
        base_sh = materialize_base(GOLDEN_BASE, os.path.join(self.tmp, "base"))
        for profile in PROFILES:
            for oci in ("0", "1"):
                for warm in ("0", "1"):
                    with self.subTest(profile=profile, oci=oci, warm=warm):
                        new = self.render(profile, "", oci=oci, warm=warm)
                        old = self.render(profile, "", oci=oci, warm=warm, script=base_sh)
                        self.assertEqual(new.count(RUNTIME_INIT_HANDLER), 1)
                        self.assertEqual(new.replace(RUNTIME_INIT_HANDLER, ""), old)

    def test_nonempty_mode_injects_only_into_egress(self):
        for profile in PROFILES:
            empty = self.render(profile, "").splitlines()
            for mode in ("all", "credential-bound"):
                with self.subTest(profile=profile, mode=mode):
                    lines = self.render(profile, mode).splitlines()
                    self.assertEqual(len(lines), len(empty) + 2)
                    idx = lines.index("        - name: OPENSANDBOX_EGRESS_FSB_INTERCEPTION_MODE")
                    self.assertEqual(lines[idx + 1], '          value: "%s"' % mode)
                    # everything else is unchanged and in place
                    self.assertEqual(lines[:idx] + lines[idx + 2:], empty)
                    # the insertion sits inside the egress container's env list
                    egress = max(i for i in range(idx) if lines[i] == "      - name: egress")
                    between = lines[egress:idx]
                    self.assertIn("        env:", between)
                    self.assertNotIn("        volumeMounts:", between)
                    self.assertTrue(all(not l.startswith("      - name: ") for l in between[1:]))
                    self.assertEqual(sum("FSB_INTERCEPTION" in l for l in lines), 1)
                    self.assertFalse(any("EXPERIMENTAL" in l for l in lines))

    def test_nonempty_mode_parses_as_yaml(self):
        try:
            import yaml  # noqa: PLC0415
        except ImportError:
            self.skipTest("PyYAML not installed")
        for profile in PROFILES:
            doc = yaml.safe_load(self.render(profile, "credential-bound"))
            containers = {c["name"]: c for c in doc["spec"]["fastletTemplate"]["spec"]["containers"]}
            egress_env = {e["name"]: e.get("value") for e in containers["egress"]["env"]}
            self.assertEqual(egress_env["OPENSANDBOX_EGRESS_FSB_INTERCEPTION_MODE"], "credential-bound")
            fastlet_env = [e["name"] for e in containers["fastlet"]["env"]]
            self.assertNotIn("OPENSANDBOX_EGRESS_FSB_INTERCEPTION_MODE", fastlet_env)
            handlers = doc["spec"]["actionHandlers"]
            self.assertEqual([handler["name"] for handler in handlers], ["egress", "runtime-init"])
            self.assertEqual(handlers[1], yaml.safe_load(RUNTIME_INIT_HANDLER)[0])


class RuntimeConfigTest(ShellCase):
    def test_rendered_execd_signing_key_path(self):
        try:
            import tomllib
        except ImportError:
            self.skipTest("tomllib requires Python >= 3.11")
        self.sourced("render_server_config", OCI_STACK="0", IDLE_PAUSE="0")
        with open(os.path.join(self.work, "gen", "osb-server-config.toml"), "rb") as handle:
            config = tomllib.load(handle)
        self.assertEqual(config["execd"]["auth_signing_key_file"],
                         "/var/run/secrets/opensandbox/execd-signing/keys.json")


# Only external osb/curl boundaries are replaced. Guest commands really execute;
# their absolute guest paths are mapped into a disposable local filesystem.
RUNTIME_BOUNDARY = r'''
import json
import os
from pathlib import Path
import subprocess
import sys

root = Path(os.environ["FIXTURE"])
args = sys.argv[2:]
kind = sys.argv[1]
log = root / "calls.jsonl"
events = [json.loads(line) for line in log.read_text().splitlines()]
with log.open("a") as handle:
    handle.write(json.dumps([kind, args]) + "\n")
if kind == "curl":
    headers = [args[i + 1] for i, value in enumerate(args) if value == "-H"]
    routes = [event for event in events if event[0] == "osb" and event[1][:2] == ["sandbox", "endpoint"]]
    assert headers[0] == "OpenSandbox-Ingress-To: fresh-target-%d" % len(routes)
    assert args[-1] == "http://fixture.invalid/metrics"
    token = headers[1].removeprefix("X-EXECD-ACCESS-TOKEN: ")
    status = {"current-secret": "CURRENT_STATUS", "source-secret": "SOURCE_STATUS",
              "invalid-token": "SOURCE_STATUS", "": "MISSING_STATUS"}[token]
    print(os.environ.get(status, "200" if token == "current-secret" else "401"), end="")
    sys.exit(int(os.environ.get("CURL_RC", "0")))
if args[:2] == ["sandbox", "endpoint"]:
    assert args == ["sandbox", "endpoint", "target", "--port", "44772", "-o", "json"]
    count = 1 + sum(event[0] == "osb" and event[1][:2] == args[:2] for event in events)
    headers = {"OpenSandbox-Ingress-To": "fresh-target-%d" % count}
    token = json.loads(os.environ.get("ENDPOINT_TOKEN", '"current-secret"'))
    if token is not None:
        headers["X-EXECD-ACCESS-TOKEN"] = token
    print(json.dumps({"headers": headers}))
    sys.exit(0)
if args[:3] == ["command", "session", "create"]:
    assert args == ["command", "session", "create", "target", "-o", "json"]
    print(os.environ.get("SESSION_JSON", '{"session_id":"old-session"}'))
    sys.exit(0)
session = args[:3] == ["command", "session", "run"]
if session:
    assert args[:6] == ["command", "session", "run", "target", "old-session", "--"]
    command = args[6:]
else:
    assert args[:4] == ["command", "run", "target", "--"]
    command = args[4:]
mode = os.environ.get("SESSION_RESULT" if session else "COMMAND_RESULT", "execute")
if mode == "empty":
    sys.exit(0)
if mode == "fail":
    # Even convincing stdout must not turn a nonzero exit into success.
    print("RUNTIME_SESSION_OK\nRUNTIME_STATE_OK\nRUNTIME_ENV=target|inherited|override|added")
    sys.exit(9)
assert command[:2] == ["sh", "-c"]
for guest, local in (("/var/tmp/fsb-runtime-state", "disk"),
                     ("/var/tmp/fsb-runtime-boot", "saved-boot"),
                     ("/proc/sys/kernel/random/boot_id", "boot"),
                     ("/dev/shm/fsb-runtime-state", "memory")):
    command[2] = command[2].replace(guest, str(root / local))
env = dict(os.environ, OPENSANDBOX_ID=os.environ.get("SESSION_IDENTITY" if session else "GUEST_ID", "source" if session else "target"),
           FSB_RUNTIME_KEEP=os.environ.get("GUEST_KEEP", "inherited"),
           FSB_RUNTIME_CHANGE=os.environ.get("GUEST_CHANGE", "override"),
           FSB_RUNTIME_ADD=os.environ.get("GUEST_ADD", "added"))
sys.exit(subprocess.run(command, env=env).returncode)
'''


class RuntimeHelpersTest(unittest.TestCase):
    """Run complete helper definitions on Bash 3, not the guarded env scripts."""

    names = ("runtime_token", "execd_api", "runtime_auth_verify", "runtime_env_verify",
             "runtime_state_seed", "runtime_state_verify")

    @classmethod
    def definitions(cls, path):
        with open(path) as handle:
            text = handle.read()
        definitions = []
        for name in cls.names:
            # These helpers have no unindented inner closing braces/heredocs.
            matches = re.findall(r"^" + name + r"\(\) \{[^\n]*\n.*?^\}", text, re.M | re.S)
            if len(matches) != 1:
                raise AssertionError("expected one complete definition of " + name)
            definitions.append(matches[0])
        return definitions

    def setUp(self):
        self.fixture = tempfile.TemporaryDirectory(prefix="runtime-helper-")
        self.addCleanup(self.fixture.cleanup)
        self.root = self.fixture.name
        self.write("calls.jsonl", "")
        self.write("disk", "source")
        self.write("boot", "boot-source\n")
        self.write("saved-boot", "boot-source\n")
        self.write("memory", "source")

    def write(self, name, content):
        with open(os.path.join(self.root, name), "w") as handle:
            handle.write(content)

    def events(self, kind="osb"):
        with open(os.path.join(self.root, "calls.jsonl")) as handle:
            return [args for event, args in map(json.loads, handle) if event == kind]

    def run_helper(self, body, **extra):
        if not HAVE_JQ:
            self.skipTest("jq required for real helper JSON assertions")
        script = "set -euo pipefail\n" + "\n".join(self.definitions(ENV_SH)) + r'''
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
pass() { printf 'PASS: %s\n' "$*"; }
osb_api() { "$PY" -c "$BOUNDARY" osb "$@"; }
curl() { "$PY" -c "$BOUNDARY" curl "$@"; }
''' + body
        env = dict(os.environ, FIXTURE=self.root, PY=sys.executable, BOUNDARY=RUNTIME_BOUNDARY,
                   VERIFY_ID="target", GATEWAY_URL="http://fixture.invalid", **extra)
        return subprocess.run(["/bin/bash", "-c", script], env=env, capture_output=True, text=True)

    def assert_verdict(self, proc, success):
        output = proc.stdout + proc.stderr
        if success:
            self.assertEqual(proc.returncode, 0, output)
            self.assertIn("PASS:", output)
        else:
            self.assertNotEqual(proc.returncode, 0, output)
            self.assertIn("FAIL:", output)
            self.assertNotIn("PASS:", output)
        for token in ("current-secret", "source-secret", "changed-secret"):
            self.assertNotIn(token, output)

    def test_helper_mirrors_match(self):
        self.assertEqual(self.definitions(ENV_SH), self.definitions(LIB_SH))

    def test_execd_api_uses_fresh_target_route_and_explicit_token(self):
        proc = self.run_helper('execd_api /metrics source-secret -o /dev/null -w "%{http_code}"\n'
                               'execd_api /metrics "" -o /dev/null -w "%{http_code}"')
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(proc.stdout, "401401")
        self.assertEqual(self.events(), [["sandbox", "endpoint", "target", "--port", "44772", "-o", "json"]] * 2)
        for index, token in enumerate(("source-secret", ""), 1):
            self.assertEqual(self.events("curl")[index - 1], [
                "-sS", "-m", "45", "-H", "OpenSandbox-Ingress-To: fresh-target-%d" % index,
                "-H", "X-EXECD-ACCESS-TOKEN: " + token, "-o", "/dev/null", "-w", "%{http_code}",
                "http://fixture.invalid/metrics"])

    def test_runtime_token_requires_nonempty_string_header(self):
        for token in ("current-secret", None, "", 123):
            with self.subTest(token=token):
                proc = self.run_helper("runtime_token", ENDPOINT_TOKEN=json.dumps(token))
                self.assertEqual(proc.returncode == 0, token == "current-secret", proc.stderr)
                self.assertEqual(proc.stdout.strip(), "current-secret" if token == "current-secret" else "")

    def test_runtime_auth_accepts_current_and_rejects_source_and_missing(self):
        self.assert_verdict(self.run_helper("runtime_auth_verify current-secret source-secret"), True)
        self.assertEqual(len(self.events("curl")), 3)
        self.assertEqual([args[6] for args in self.events("curl")], [
            "X-EXECD-ACCESS-TOKEN: current-secret", "X-EXECD-ACCESS-TOKEN: source-secret",
            "X-EXECD-ACCESS-TOKEN: "])

    def test_runtime_auth_rejects_bad_status_or_changed_or_missing_token(self):
        for extra in ({"SOURCE_STATUS": "200"}, {"MISSING_STATUS": "200"},
                      {"CURRENT_STATUS": "503"}, {"CURRENT_STATUS": "401"},
                      {"ENDPOINT_TOKEN": '"changed-secret"'}, {"ENDPOINT_TOKEN": "null"},
                      {"ENDPOINT_TOKEN": '""'}, {"CURL_RC": "7"}):
            with self.subTest(extra=extra):
                self.assert_verdict(self.run_helper("runtime_auth_verify current-secret source-secret", **extra), False)

    def test_runtime_env_executes_guest_command(self):
        self.assert_verdict(self.run_helper("runtime_env_verify override added"), True)
        self.assertEqual(len(self.events()), 1)

    def test_runtime_env_rejects_wrong_identity_and_lost_or_unapplied_env(self):
        for extra in ({"GUEST_ID": "source"}, {"GUEST_KEEP": ""}, {"GUEST_CHANGE": "original"},
                      {"GUEST_ADD": ""}, {"COMMAND_RESULT": "empty"}, {"COMMAND_RESULT": "fail"}):
            with self.subTest(extra=extra):
                self.assert_verdict(self.run_helper("runtime_env_verify override added", **extra), False)

    def test_runtime_state_seed_writes_state_and_returns_session(self):
        proc = self.run_helper("runtime_state_seed")
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(proc.stdout.strip(), "old-session")
        for name, expected in (("disk", "target"), ("memory", "target"), ("saved-boot", "boot-source\n")):
            with open(os.path.join(self.root, name)) as handle:
                self.assertEqual(handle.read(), expected)
        self.assertEqual(self.events()[-1], ["command", "session", "create", "target", "-o", "json"])

    def test_runtime_state_seed_fails_on_command_or_missing_session(self):
        for extra in ({"COMMAND_RESULT": "fail"}, {"SESSION_JSON": "{}"}, {"SESSION_JSON": '{"session_id":""}'}):
            with self.subTest(extra=extra):
                proc = self.run_helper("runtime_state_seed", **extra)
                self.assertNotEqual(proc.returncode, 0, proc.stdout + proc.stderr)

    def test_full_state_preserves_boot_memory_and_original_session_env(self):
        self.assert_verdict(self.run_helper("runtime_state_verify source full old-session"), True)
        calls = self.events()
        self.assertEqual(len(calls), 2)
        self.assertEqual(calls[0][-3:], ["sh", "source", "full"])
        self.assertEqual(calls[1][:6], ["command", "session", "run", "target", "old-session", "--"])
        self.assertEqual(calls[1][-2:], ["sh", "source"])

    def test_rootfs_state_requires_new_boot_no_memory_and_never_uses_old_session(self):
        self.write("boot", "boot-clone\n")
        os.unlink(os.path.join(self.root, "memory"))
        self.assert_verdict(self.run_helper("runtime_state_verify source rootfsOnly old-session",
                                           SESSION_RESULT="fail"), True)
        self.assertEqual(len(self.events()), 1)
        self.assertEqual(self.events()[0][-3:], ["sh", "source", "rootfsOnly"])

    def test_state_rejects_empty_or_failing_commands_and_full_session(self):
        for mode in ("full", "rootfsOnly"):
            if mode == "rootfsOnly":
                self.write("boot", "boot-clone\n")
                os.unlink(os.path.join(self.root, "memory"))
            for result in ("empty", "fail"):
                with self.subTest(mode=mode, result=result):
                    self.assert_verdict(self.run_helper("runtime_state_verify source " + mode + " old-session",
                                                       COMMAND_RESULT=result), False)
        self.write("boot", "boot-source\n")
        self.write("memory", "source")
        for extra in ({"SESSION_RESULT": "empty"}, {"SESSION_RESULT": "fail"}, {"SESSION_IDENTITY": "target"}):
            with self.subTest(extra=extra):
                self.assert_verdict(self.run_helper("runtime_state_verify source full old-session", **extra), False)

    def test_state_guest_assertions_reject_wrong_disk_boot_and_memory(self):
        for mode, disk, boot, memory in (
                ("full", "wrong", "boot-source\n", "source"),
                ("full", "source", "boot-clone\n", "source"),
                ("full", "source", "boot-source\n", None),
                ("full", "source", "boot-source\n", "wrong"),
                ("rootfsOnly", "wrong", "boot-clone\n", None),
                ("rootfsOnly", "source", "boot-source\n", None),
                ("rootfsOnly", "source", "boot-clone\n", "source")):
            with self.subTest(mode=mode, disk=disk, boot=boot, memory=memory):
                self.write("disk", disk)
                self.write("boot", boot)
                self.write("memory", memory or "")
                if memory is None:
                    os.unlink(os.path.join(self.root, "memory"))
                self.assert_verdict(self.run_helper("runtime_state_verify source " + mode + " old-session"), False)


class RuntimeInitSdkTest(ShellCase):
    def test_sdk_e2e_selects_runtime_init_pool(self):
        with open(os.path.join(self.work, "template-id"), "w") as handle:
            handle.write("tpl-1")
        body = r'''
kind() { printf '%s\n' "$KIND_CLUSTER"; }
curl() { return 0; }
docker() { printf '192.0.2.1\n'; }
log() { :; }
uv() { printf '%s|%s\n' "$OPENSANDBOX_TEST_FSB_RUNTIME_INIT_POOL" "$*"; }
sdk_e2e
'''
        for profile in PROFILES:
            for override in ("", "custom-runtime-pool"):
                with self.subTest(profile=profile, override=override):
                    proc = self.sourced(body, OCI_STACK="0", POOL_MODE=pool_mode_for(profile),
                                        OPENSANDBOX_TEST_FSB_RUNTIME_INIT_POOL=override)
                    self.assertEqual(proc.stdout.strip(),
                                     f"{override or profile}|run pytest tests/test_fsb_e2e.py")


# Records the lane's stage registrations without running any stage.
LANES = r'''
require_live_stack() { :; }
wait_for() { :; }
pass() { :; }
log() { :; }
jq() { cat >/dev/null; return 0; }
ublk_pool_state() { echo '[]'; }
run_stage() { printf 'RUN|%s|%s|%s\n' "$1" "$2" "${3:-}"; }
stage_begin() { printf 'BEGIN|%s\n' "$1"; }
source() { printf 'SOURCE|%s\n' "$*"; builtin source "$@"; }
mkdir -p "$WORK"; echo tpl-native > "$WORK/template-id"
OCI_TEMPLATE_ID=tpl-oci
verify_native
verify_overlaybd
printf 'UNVERIFIED|%s\n' "${STAGE_UNVERIFIED[@]+${STAGE_UNVERIFIED[@]}}"
'''


class StageGateTest(ShellCase):
    def lanes(self, mode, oci_stack="1", script=ENV_SH):
        out = self.sourced(LANES, script=script, EGRESS_INTERCEPTION_MODE=mode, OCI_STACK=oci_stack).stdout
        script_dir = os.path.dirname(os.path.abspath(script))
        return [l.replace(script_dir, "<SCRIPT_DIR>") for l in out.splitlines()
                if l.startswith(("RUN|", "BEGIN|", "UNVERIFIED|", "SOURCE|"))]

    def test_default_registers_bound_and_all_keeps_control_stages(self):
        off = self.lanes("all")
        self.assertEqual(self.lanes(""), self.lanes("credential-bound"))
        self.assertTrue(any(l.startswith("RUN|exchange resolver verify") and "|exchange_resolver_verify|tpl-oci" in l
                            for l in off))
        self.assertFalse(any(l.startswith("BEGIN|") for l in off))
        self.assertFalse(any("credential-bound" in l for l in off))
        self.assertIn("UNVERIFIED|", off)

    @unittest.skipUnless(git_available(GOLDEN_BASE), "golden baseline commit not available")
    def test_off_stage_list_matches_baseline(self):
        base_sh = materialize_base(GOLDEN_BASE, os.path.join(self.tmp, "base"))
        self.assertEqual(self.lanes("all"), self.lanes("", script=base_sh))

    def test_native_rootfs_only_stage_registers_on_the_oci_lane(self):
        # Both lanes register the stage by default; the native lane publishes
        # an s3:// manifest, the overlaybd lane an oci:// pair.
        off = self.lanes("")
        self.assertIn("RUN|rootfs-only snapshot verify (native template, FSEP-0001)|rootfs_only_verify|tpl-native", off)
        self.assertIn("RUN|rootfs-only snapshot verify (overlaybd template, FSEP-0001)|rootfs_only_verify|tpl-oci", off)

    def test_native_rootfs_only_stage_skips_without_the_oci_stack(self):
        # OCI_STACK=0 native-only stacks cannot cold-boot a rootfs-only
        # artifact: the FSEP-0001 restore kernel is staged on the OCI lane
        # only, so the native stage must not register — and the overlaybd
        # lane (the other rootfs-only registration) is a no-op there too.
        off = self.lanes("", oci_stack="0")
        self.assertFalse(any("rootfs_only_verify" in l for l in off))
        self.assertFalse(any("rootfs-only snapshot verify (native template" in l for l in off))

    def test_credential_bound_registers_both_lanes_and_runs_exchange(self):
        off = self.lanes("all")
        cb = self.lanes("credential-bound")
        cb_runs = [l for l in cb if "credential_bound_verify" in l]
        self.assertEqual(cb_runs, [
            "RUN|credential-bound interception verify (native template, OSEP-0023)|credential_bound_verify|tpl-native",
            "RUN|credential-bound interception verify (overlaybd template, OSEP-0023)|credential_bound_verify|tpl-oci",
        ])
        # the one real implementation is sourced for each lane; no placeholder
        self.assertEqual([l for l in cb if l.startswith("SOURCE|")],
                         ["SOURCE|<SCRIPT_DIR>/verify/credential-bound.sh"] * 2)
        self.assertEqual([l for l in cb if l.startswith(("BEGIN|", "UNVERIFIED|"))], ["UNVERIFIED|"])
        self.assertTrue(any("exchange_resolver_verify" in l for l in cb))
        self.assertFalse(any("NOT_RUN" in l for l in cb))
        # every other off-mode stage is still registered, in order
        kept = [l for l in cb if l.startswith("RUN|") and "credential_bound_verify" not in l]
        self.assertEqual(kept, [l for l in off if l.startswith("RUN|")])

    def test_verify_credential_bound_delta_requires_mode_and_covers_egress_stages(self):
        delta_body = r'''
require_live_stack() { :; }
printf '%s' tpl-native > "$WORK/template-id"
printf '%s' tpl-oci > "$WORK/overlaybd-template-id"
run_stage() { printf 'RUN|%s|%s|%s\n' "$1" "$2" "${3:-}"; }
stage_begin() { printf 'BEGIN|%s\n' "$1"; }
stage_end() { :; }
source() { printf 'SOURCE|%s\n' "$1"; }
verify_credential_bound
printf 'UNVERIFIED|%s\n' "${STAGE_UNVERIFIED[*]:-}"
'''
        wrong = self.sourced(delta_body, EGRESS_INTERCEPTION_MODE="all", check=False)
        self.assertNotEqual(wrong.returncode, 0)
        self.assertIn("EGRESS_INTERCEPTION_MODE=credential-bound", wrong.stderr)

        out = self.sourced(delta_body, EGRESS_INTERCEPTION_MODE="credential-bound", OCI_STACK="1").stdout
        default = self.sourced(delta_body, EGRESS_INTERCEPTION_MODE="", OCI_STACK="1").stdout
        self.assertEqual(default.replace("interception=default", "interception=credential-bound"), out)
        fallback = self.sourced(delta_body.replace("verify_credential_bound\n", "verify_egress_mode\n"),
                                EGRESS_INTERCEPTION_MODE="all", OCI_STACK="1").stdout
        self.assertIn("interception=all", fallback)
        for stage in ("network-security-rules", "vault_lifecycle_verify", "mitm_ca_chain_verify",
                      "exchange_resolver_verify", "snapshot_verify"):
            self.assertIn(stage, fallback)
        self.assertNotIn("credential_bound_verify", fallback)
        script_dir = os.path.dirname(os.path.abspath(ENV_SH))
        lines = [l.replace(script_dir, "<SCRIPT_DIR>") for l in out.splitlines()
                 if l.startswith(("RUN|", "BEGIN|", "UNVERIFIED|", "SOURCE|"))]
        self.assertEqual(lines, [
            "RUN|SandboxPool firecracker-egress-pool switch (egress interception=credential-bound)|switch_pool_egress_mode|",
            "RUN|egress network-security-rules verify (configmap -> kernel -> live traffic)|<SCRIPT_DIR>/verify/network-security-rules.sh|",
            "SOURCE|<SCRIPT_DIR>/verify/credential-bound.sh",
            "RUN|credential-bound interception verify (native template, OSEP-0023)|credential_bound_verify|tpl-native",
            "RUN|vault lifecycle verify (overlaybd template)|vault_lifecycle_verify|tpl-oci",
            "RUN|MITM CA chain verify (overlaybd template)|mitm_ca_chain_verify|tpl-oci",
            "RUN|exchange resolver verify (overlaybd template, OSEP-0025)|exchange_resolver_verify|tpl-oci",
            "RUN|snapshot verify (overlaybd template)|snapshot_verify|tpl-oci",
            "SOURCE|<SCRIPT_DIR>/verify/credential-bound.sh",
            "RUN|credential-bound interception verify (overlaybd template, OSEP-0023)|credential_bound_verify|tpl-oci",
            "UNVERIFIED|",
        ])

    def test_verify_credential_bound_fallback_probes_ublk_before_overlaybd_build(self):
        delta_body = r'''
require_live_stack() { :; }
printf '%s' tpl-native > "$WORK/template-id"
rm -f "$WORK/overlaybd-template-id"
run_stage() { printf 'RUN|%s|%s|%s\n' "$1" "$2" "${3:-}"; }
stage_begin() { printf 'BEGIN|%s\n' "$1"; }
source() { :; }
verify_credential_bound
'''
        out = self.sourced(delta_body, EGRESS_INTERCEPTION_MODE="credential-bound", OCI_STACK="1").stdout
        runs = [l for l in out.splitlines() if l.startswith("RUN|")]
        probe_idx = runs.index("RUN|ublk add/del probe (node daemon -> kernel path)|ublk_probe_or_heal|")
        build_idx = runs.index("RUN|SandboxTemplate build (overlaybd, oci:// publication)|template_up_overlaybd|")
        self.assertLess(probe_idx, build_idx)

    def test_drain_predicates_fail_closed_on_kubectl_error(self):
        body = r'''
kubectl() { return 1; }
no_active_sandboxes && echo "FAIL:no_active_sandboxes_opened" || echo "OK:no_active_sandboxes_closed"
pool_fastlet_pods_gone && echo "FAIL:pool_fastlet_pods_gone_opened" || echo "OK:pool_fastlet_pods_gone_closed"
egress_interception_mode_applied && echo "FAIL:mode_opened" || echo "OK:mode_closed"
kubectl() { echo ""; return 0; }
no_active_sandboxes && echo "OK:no_active_sandboxes_empty" || echo "FAIL:no_active_sandboxes_empty"
pool_fastlet_pods_gone && echo "OK:pool_fastlet_pods_gone_empty" || echo "FAIL:pool_fastlet_pods_gone_empty"
'''
        out = self.sourced(body, EGRESS_INTERCEPTION_MODE="credential-bound").stdout.splitlines()
        self.assertIn("OK:no_active_sandboxes_closed", out)
        self.assertIn("OK:pool_fastlet_pods_gone_closed", out)
        self.assertIn("OK:mode_closed", out)
        self.assertIn("OK:no_active_sandboxes_empty", out)
        self.assertIn("OK:pool_fastlet_pods_gone_empty", out)
        self.assertFalse(any(l.startswith("FAIL:") for l in out), out)

    def test_switch_pool_egress_mode_scopes_namespace_and_orders_steps(self):
        body = r'''
require_live_stack() { :; }
pool_up() { printf 'pool_up\n' >> "$CALLS"; }
wait_for() {
	printf 'wait_for %s\n' "$3" >> "$CALLS"
	"$3" || return 1
}
kubectl() {
	printf 'kubectl %s\n' "$*" >> "$CALLS"
	case "$*" in
		"-n opensandbox-dataplane get sandboxes -o name") echo ""; return 0 ;;
		"-n opensandbox-dataplane get sandboxpool firecracker-egress-pool") return 0 ;;
		"-n opensandbox-dataplane delete sandboxpool firecracker-egress-pool --wait --timeout=300s") return 0 ;;
		"-n opensandbox-dataplane get pods -l app=sandbox-fastlet,fast-sandbox.io/pool=firecracker-egress-pool -o name") echo ""; return 0 ;;
		*"get pods -l app=sandbox-fastlet,fast-sandbox.io/pool=firecracker-egress-pool -o json") echo '{"items":[{"spec":{"containers":[{"name":"egress","env":[{"name":"OPENSANDBOX_EGRESS_FSB_INTERCEPTION_MODE","value":"credential-bound"}]}]}}]}'; return 0 ;;
		*) return 1 ;;
	esac
}
switch_pool_egress_mode
'''
        self.sourced(body, EGRESS_INTERCEPTION_MODE="credential-bound")
        calls = self.calls_made().splitlines()
        self.assertEqual(calls[:7], [
            "wait_for no_active_sandboxes",
            "kubectl -n opensandbox-dataplane get sandboxes -o name",
            "kubectl -n opensandbox-dataplane get sandboxpool firecracker-egress-pool",
            "kubectl -n opensandbox-dataplane delete sandboxpool firecracker-egress-pool --wait --timeout=300s",
            "wait_for pool_fastlet_pods_gone",
            "kubectl -n opensandbox-dataplane get pods -l app=sandbox-fastlet,fast-sandbox.io/pool=firecracker-egress-pool -o name",
            "pool_up",
        ])
        self.assertIn("wait_for egress_interception_mode_applied", calls[7:])


GATE = r'''
exchange_resolver_verify() { echo "EXCHANGE-RAN tpl=$1"; }
exchange_stage "exchange resolver verify (overlaybd template, OSEP-0025)" tpl-oci
run_stage "other stage" true
stage_summary
printf 'ORDER|%s\n' "${STAGE_ORDER[@]}"
'''

LANE = r'''
# Set after the source: the script's top-level OCI_TEMPLATE_ID="" init wipes
# any ambient value (the same order verify_native itself runs under).
OCI_TEMPLATE_ID=%(oci_template_id)s
LANE_TEMPLATE_ID=%(template_id)s
read -r lane scheme <<< "$(rootfs_only_lane "$LANE_TEMPLATE_ID")"
printf '%%s|%%s\n' "$lane" "$scheme"
'''


@unittest.skipUnless(BASH, "bash >= 4 is required to source the env scripts")
class RootfsOnlyLaneTest(ShellCase):
    """rootfs_only_lane picks the durable-artifact assertion for
    rootfs_only_verify: oci:// on the overlaybd lane, s3:// on native."""

    def lane(self, template_id, oci_template_id=""):
        body = LANE % {"oci_template_id": shlex.quote(oci_template_id),
                       "template_id": shlex.quote(template_id)}
        return self.sourced(body).stdout.strip()

    def test_explicit_oci_template_selects_the_overlaybd_lane(self):
        self.assertEqual(self.lane("tpl-oci", oci_template_id="tpl-oci"), "overlaybd|oci://")

    def test_native_template_selects_the_native_lane(self):
        self.assertEqual(self.lane("tpl-native", oci_template_id="tpl-oci"), "native|s3://")

    def test_empty_oci_template_id_selects_the_native_lane(self):
        # Native-only stacks leave OCI_TEMPLATE_ID empty (the script
        # initializes it to ""), so the lane must default to native.
        self.assertEqual(self.lane("tpl-native"), "native|s3://")


class StageSummaryTest(ShellCase):
    def gate(self, mode, script=ENV_SH):
        proc = self.sourced(GATE, script=script, EGRESS_INTERCEPTION_MODE=mode)
        return proc.stdout, proc.stderr

    def test_off_runs_exchange_and_summary_has_no_list(self):
        for script in (ENV_SH, LIB_SH):
            out, _ = self.gate("", script)
            self.assertIn("EXCHANGE-RAN tpl=tpl-oci", out)
            self.assertIn("ORDER|exchange resolver verify (overlaybd template, OSEP-0025)", out)
            self.assertNotIn("not verified", out)
            self.assertNotIn("BLOCKED", out)

    def test_credential_bound_runs_exchange(self):
        for script in (ENV_SH, LIB_SH):
            out, err = self.gate("credential-bound", script)
            self.assertIn("EXCHANGE-RAN tpl=tpl-oci", out)
            self.assertNotIn("BLOCKED", out + err)
            self.assertIn("ORDER|exchange", out)
            self.assertEqual(out.count("OK in"), 2)

    def test_credential_bound_item_is_a_real_stage(self):
        # Only the verifier body is replaced (after the real file is sourced);
        # stage registration, timing and summary are the real ones.
        body = ('source() { builtin source "$@"; credential_bound_verify() { echo "CBV-RAN tpl=$1"; }; }\n'
                'credential_bound_stage "cb item" tpl-x\nrun_stage "other stage" true\nstage_summary\n'
                'printf "ORDER|%s\\n" "${STAGE_ORDER[@]}"\n')
        for mode in ("all",):
            out = self.sourced(body, EGRESS_INTERCEPTION_MODE=mode)
            self.assertNotIn("cb item", out.stdout + out.stderr)
            self.assertNotIn("CBV-RAN", out.stdout)
        cb = self.sourced(body, EGRESS_INTERCEPTION_MODE="credential-bound")
        self.assertIn("CBV-RAN tpl=tpl-x", cb.stdout)
        self.assertIn("ORDER|cb item", cb.stdout)
        self.assertNotIn("not verified", cb.stdout)
        self.assertNotIn("NOT_RUN", cb.stdout + cb.stderr)
        self.assertEqual(cb.stdout.count("OK in"), 2)

    @unittest.skipUnless(git_available(GOLDEN_BASE), "golden baseline commit not available")
    def test_off_summary_matches_baseline(self):
        base_sh = materialize_base(GOLDEN_BASE, os.path.join(self.tmp, "base"))
        body = 'run_stage "a" true\nrun_stage "b" true\nstage_summary\n'
        new = self.sourced(body, EGRESS_INTERCEPTION_MODE="").stdout
        old = self.sourced(body, script=base_sh).stdout
        self.assertEqual(new, old)

    def test_vault_direct_entry_gate(self):
        body = 'exchange_resolver_verify() { echo EXCHANGE-RAN; }\nexchange_stage "x" ""\n'
        off = self.sourced(body, script=VAULT_SH, EGRESS_INTERCEPTION_MODE="")
        self.assertIn("EXCHANGE-RAN", off.stdout)
        cb = self.sourced(body, script=VAULT_SH, EGRESS_INTERCEPTION_MODE="credential-bound")
        self.assertIn("EXCHANGE-RAN", cb.stdout)
        self.assertIn("OK in", cb.stdout)
        self.assertNotIn("BLOCKED", cb.stdout + cb.stderr)

class ExchangeOutageTest(ShellCase):
    def test_exchange_probe_preserves_command_stderr(self):
        stub = os.path.join(self.tmp, "curl")
        with open(stub, "w") as handle:
            handle.write('#!/bin/sh\nprintf "000"\nexit 28\n')
        os.chmod(stub, 0o755)
        body = r'''
VERIFY_ID=subject
osb_api() { echo 'osb diagnostic marker' >&2; shift 4; "$@"; }
exchange_vault_fails_closed || :
'''
        for script in (VAULT_SH, ENV_SH):
            with self.subTest(script=script):
                self.sourced(body, script=script, EGRESS_INTERCEPTION_MODE="credential-bound",
                             PATH=self.tmp + os.pathsep + os.environ["PATH"])
                with open(os.path.join(self.work, "logs", "exchange-guest-curl.err")) as log:
                    self.assertIn("osb diagnostic marker", log.read())

    def test_only_reply_or_reset_counts_as_subject_outage(self):
        stub = os.path.join(self.tmp, "curl")
        with open(stub, "w") as handle:
            handle.write('#!/bin/sh\nprintf "%s" "$MOCK_STATUS"\nexit "$MOCK_RC"\n')
        os.chmod(stub, 0o755)
        body = r'''
VERIFY_ID=subject
osb_api() { shift 4; "$@"; }
if exchange_vault_fails_closed; then echo DENIED; else echo NOT_DENIED; fi
'''
        for script in (VAULT_SH, ENV_SH):
            for mode, cases in (
                ("", (("000", "52", "DENIED"), ("000", "56", "DENIED"),
                      ("000", "28", "NOT_DENIED"), ("407", "0", "NOT_DENIED"))),
                ("credential-bound", (("000", "52", "DENIED"), ("000", "56", "DENIED"),
                                      ("000", "28", "NOT_DENIED"), ("000", "7", "NOT_DENIED"),
                                      ("200", "0", "NOT_DENIED"), ("407", "0", "NOT_DENIED"))),
                ("all", (("407", "0", "DENIED"), ("000", "52", "NOT_DENIED"))),
            ):
                for status, rc, expected in cases:
                    with self.subTest(script=script, mode=mode, status=status, rc=rc):
                        result = self.sourced(body, script=script, EGRESS_INTERCEPTION_MODE=mode,
                                              PATH=self.tmp + os.pathsep + os.environ["PATH"],
                                              MOCK_STATUS=status, MOCK_RC=rc)
                        self.assertEqual(result.stdout.strip(), expected)
                        if mode == "credential-bound" and expected == "NOT_DENIED":
                            with open(os.path.join(self.work, "logs", "exchange-guest-curl.err")) as log:
                                self.assertIn("http_code=%s curl_rc=%s" % (status, rc), log.read())


class ReportingTest(ShellCase):
    def test_mode_in_summary_and_failure_dump(self):
        for mode in ("", "all", "credential-bound"):
            with self.subTest(mode=mode):
                body = r'''
runtime_pods() { :; }
first_pool_pod() { :; }
git() { return 1; }
findmnt() { return 1; }
FSB_DIR="$WORK/absent"
MITM_CA_DIR="$WORK/absent-ca"
TEMPLATE_ID=""
env_summary
failure_dump mode
cat "$LOGS_DIR"/failure-mode-*.txt
'''
                # Keep the real diagnostic function; stub only external tools.
                script = 'source "%s"\nsaved=$(declare -f failure_dump)\n%s\neval "$saved"\n%s' % (ENV_SH, COMMON_STUBS, body)
                out = self.bash(script, EGRESS_INTERCEPTION_MODE=mode).stdout
                pool = next(line for line in out.splitlines() if "(runtime=firecracker" in line)
                self.assertIn(", interception=" + (mode or "default") + ", effective=" +
                              (mode or "credential-bound") + ", poolMin=", pool)
                self.assertIn("EGRESS_INTERCEPTION_MODE=" + mode + "\n", out)

    def test_standalone_failure_dump_records_mode(self):
        script = 'source "%s"\nsaved=$(declare -f failure_dump)\n%s\neval "$saved"\ngit() { return 1; }\nFSB_DIR="$WORK/absent"\nfailure_dump mode\ncat "$LOGS_DIR"/failure-mode-*.txt' % (LIB_SH, COMMON_STUBS)
        self.assertIn("EGRESS_INTERCEPTION_MODE=credential-bound\n",
                      self.bash(script, EGRESS_INTERCEPTION_MODE="credential-bound").stdout)


class WorkflowBaselineTest(ShellCase):
    def test_guard_and_tests_share_job_baseline(self):
        import yaml
        with open(os.path.join(REPO, ".github/workflows/fast-sandbox-test.yml")) as handle:
            job = yaml.safe_load(handle)["jobs"]["verifier-tests"]
        baseline = job["env"]["CBV_GOLDEN_BASE"]
        guard = next(s for s in job["steps"] if s.get("name") == "Verify local test prerequisites")
        runner = next(s for s in job["steps"] if s.get("name") == "Run verifier regression tests")
        for step in (guard, runner):
            self.assertNotIn("CBV_GOLDEN_BASE", step.get("env", {}))
        for value in (baseline, "HEAD"):
            env = dict(job["env"], CBV_GOLDEN_BASE=value)
            proc = subprocess.run([BASH, "-c", guard["run"]], cwd=REPO,
                                  env=dict(os.environ, **env), capture_output=True, text=True)
            self.assertEqual(proc.returncode, 0, proc.stderr)
            code = "import runpy; print(runpy.run_path(%r)['GOLDEN_BASE'])" % __file__
            proc = subprocess.run([sys.executable, "-c", code], cwd=REPO,
                                  env=dict(os.environ, **env), capture_output=True, text=True, check=True)
            self.assertEqual(proc.stdout.strip(), value)
        missing = "missing-osep23-test-baseline"
        proc = subprocess.run([BASH, "-c", guard["run"]], cwd=REPO,
                              env=dict(os.environ, CBV_GOLDEN_BASE=missing), capture_output=True, text=True)
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("::error::golden baseline commit " + missing, proc.stdout)

    def test_egress_modes_collapse_and_delta_gating(self):
        import yaml
        with open(os.path.join(REPO, ".github/workflows/fast-sandbox-test.yml")) as handle:
            wf = yaml.safe_load(handle)
        resolve = wf["jobs"]["egress-modes"]["steps"][0]["run"]
        for event_name, requested, want_matrix, want_delta in (
            ("pull_request", "", '[""]', "true"),
            ("workflow_dispatch", "default,all", '[""]', "true"),
            ("workflow_dispatch", "default,credential-bound", '[""]', "false"),
            ("workflow_dispatch", "all", '["all"]', "false"),
            ("workflow_dispatch", "credential-bound,all", '["credential-bound"]', "true"),
            ("workflow_dispatch", "all,default,credential-bound,all", '[""]', "true"),
            ("workflow_dispatch", "default", '[""]', "false"),
            ("workflow_dispatch", "credential-bound", '["credential-bound"]', "false"),
        ):
            with self.subTest(event_name=event_name, requested=requested):
                gh_out = os.path.join(self.tmp, "gh_output")
                open(gh_out, "w").close()
                env = dict(os.environ, EVENT_NAME=event_name, REQUESTED=requested, GITHUB_OUTPUT=gh_out)
                proc = subprocess.run([BASH, "-c", resolve], cwd=REPO, env=env, capture_output=True, text=True)
                self.assertEqual(proc.returncode, 0, proc.stderr)
                with open(gh_out) as fh:
                    kv = dict(line.strip().split("=", 1) for line in fh if "=" in line)
                self.assertEqual(kv["matrix"], want_matrix)
                self.assertEqual(kv["run_all_delta"], want_delta)

        caller_job = wf["jobs"]["integration"]
        self.assertEqual(caller_job.get("uses"), "./.github/workflows/fast-sandbox-e2e.yml")
        self.assertEqual(
            caller_job["with"]["run_all_delta"],
            "${{ needs.egress-modes.outputs.run_all_delta == 'true' }}",
        )
        self.assertEqual(
            caller_job["with"]["egress_interception_mode"],
            "${{ matrix.egress_interception_mode }}",
        )
        with open(os.path.join(REPO, ".github/workflows/fast-sandbox-e2e.yml")) as handle:
            reusable = yaml.safe_load(handle)
        steps = reusable["jobs"]["e2e"]["steps"]
        delta_steps = [s for s in steps if s.get("name") in (
            "Run all fallback egress verify (OSEP-0023)",
            "Run all fallback SDK egress e2e (OSEP-0023)",
        )]
        self.assertEqual(len(delta_steps), 2)
        for step in delta_steps:
            self.assertEqual(
                step.get("if"),
                "inputs.run_all_delta && inputs.egress_interception_mode != 'all'",
            )
        for step in delta_steps:
            self.assertIn("EGRESS_INTERCEPTION_MODE=all", step["run"])
        self.assertIn("verify-egress-mode", delta_steps[0]["run"])
        unknown = subprocess.run([BASH, "-c", resolve], cwd=REPO,
                                 env=dict(os.environ, EVENT_NAME="workflow_dispatch", REQUESTED="unknown",
                                          GITHUB_OUTPUT=os.path.join(self.tmp, "unknown")),
                                 capture_output=True, text=True)
        self.assertNotEqual(unknown.returncode, 0)
        self.assertIn("unknown egress mode", unknown.stdout)
        sdk_step = next(s for s in delta_steps if "SDK egress" in s["name"])
        for test_name in (
            "test_02_sandbox_surface_and_egress_methods",
            "test_02b_network_policy_port_scoped_contract",
            "test_02c_network_policy_port_scoped_enforcement",
        ):
            self.assertIn(test_name, sdk_step["run"])


class SourcingTest(ShellCase):
    def test_sourcing_keeps_monolith_state(self):
        body = r'''
run_stage "earlier" true
before="$(declare -f wait_for run_stage stage_summary | cksum) ${#STAGE_ORDER[@]} $STAGE_N $WORK $LOGS_DIR"
source "$SCRIPT_DIR/verify/credential-bound.sh"
after="$(declare -f wait_for run_stage stage_summary | cksum) ${#STAGE_ORDER[@]} $STAGE_N $WORK $LOGS_DIR"
[[ "$before" == "$after" ]] && echo SAME
declare -F credential_bound_verify >/dev/null && echo DEFINED
[[ -z "${_FSB_ENV_LIB_SOURCED:-}" ]] && echo NO-LIB
'''
        out = self.sourced(body, EGRESS_INTERCEPTION_MODE="credential-bound").stdout
        self.assertIn("SAME", out)
        self.assertIn("DEFINED", out)
        self.assertIn("NO-LIB", out)

    def test_verify_refuses_wrong_mode_and_xtrace(self):
        body = 'source "$SCRIPT_DIR/verify/credential-bound.sh"\nfail() { echo "FAIL:$*"; exit 7; }\ncredential_bound_verify tpl'
        proc = self.sourced(body, check=False, EGRESS_INTERCEPTION_MODE="all")
        self.assertEqual(proc.returncode, 7)
        self.assertIn("requires default or EGRESS_INTERCEPTION_MODE=credential-bound", proc.stdout)
        proc = self.sourced("set -x\n" + body, check=False, EGRESS_INTERCEPTION_MODE="credential-bound")
        self.assertEqual(proc.returncode, 7)
        self.assertIn("refuses to run under xtrace", proc.stdout)
        self.assertEqual(self.calls_made(), "")


@unittest.skipUnless(BASH and HAVE_JQ and HAVE_OPENSSL, "needs bash>=4, jq and openssl")
class CleanupTest(ShellCase):
    def test_failure_path_removes_only_its_fixtures(self):
        ca = os.path.join(self.work, "mitm-ca")
        os.makedirs(ca)
        for name in ("tls.crt", "echo.crt", "echo.key"):
            with open(os.path.join(ca, name), "w") as handle:
                handle.write("dummy\n")
        body = r'''
source "$SCRIPT_DIR/verify/credential-bound.sh"
load_mitm_ca_fingerprint() { MITM_CA_FINGERPRINT=abc; }
kind_network() { echo kind; }
docker() {
	printf 'docker %s\n' "$*" >> "$CALLS"
	case "$1" in
		run) [[ "$2" == "-d" ]] && return 0; return 1 ;;   # origin starts, host probe fails
		inspect) echo 172.18.0.9 ;;
		*) return 0 ;;
	esac
}
wait_for() { "${@:3}" >/dev/null 2>&1 || fail "$1"; }
fail() { echo "FAIL:$*"; exit 9; }
CB_SANDBOXES=(pre-existing-should-reset)
credential_bound_verify tpl
'''
        proc = self.sourced(body, check=False, EGRESS_INTERCEPTION_MODE="credential-bound")
        self.assertEqual(proc.returncode, 9, proc.stdout + proc.stderr)
        calls = self.calls_made().splitlines()
        runs = [c for c in calls if c.startswith("docker run -d")]
        self.assertEqual(len(runs), 1)
        name = runs[0].split("--name ", 1)[1].split()[0]
        self.assertTrue(name.startswith("fast-sandbox-env-cb-origin-"))
        self.assertIn("--label opensandbox.io/fast-sandbox-env-fixture=credential-bound-origin", runs[0])
        self.assertIn("--label opensandbox.io/fast-sandbox-env-cluster=", runs[0])
        self.assertEqual(calls[-1], "docker rm -f %s" % name)
        self.assertEqual([c for c in calls if c.startswith("docker rm")], ["docker rm -f %s" % name])
        self.assertFalse(any("pre-existing-should-reset" in c for c in calls))
        gen = os.path.join(self.work, "gen")
        self.assertEqual([d for d in os.listdir(gen) if d.startswith("credential-bound.")], [])

    def test_cleanup_kills_registered_sandboxes(self):
        body = r'''
source "$SCRIPT_DIR/verify/credential-bound.sh"
osb_api() { printf 'osb %s\n' "$*" >> "$CALLS"; }
CB_SANDBOXES=(sbx-1 sbx-2)
cb_forget_sandbox sbx-1
CB_ORIGIN_CONTAINER=fast-sandbox-env-cb-origin-test
cb_cleanup
'''
        self.sourced(body, EGRESS_INTERCEPTION_MODE="credential-bound")
        self.assertEqual(self.calls_made().splitlines(), [
            "osb sandbox kill sbx-2",
            "docker rm -f fast-sandbox-env-cb-origin-test",
        ])


@unittest.skipUnless(BASH and os.path.isdir("/proc/self"), "needs bash>=4 and a Linux /proc")
class PodPidScanTest(ShellCase):
    def test_scanner_matches_target_not_itself(self):
        sleeper = subprocess.Popen(["/bin/sleep", "60"])
        try:
            body = r'''
source "$SCRIPT_DIR/verify/credential-bound.sh"
kubectl() { while [[ "$1" != "--" ]]; do shift; done; shift; "$@"; }
printf 'ARGV0|%s\n' "$(cb_pod_pids pod argv0 /bin/sleep)"
printf 'SCRIPT|%s\n' "$(cb_pod_pids pod script sleep)"
printf 'NONE|%s\n' "$(cb_pod_pids pod argv0 /no/such/binary)"
'''
            out = self.sourced(body, EGRESS_INTERCEPTION_MODE="credential-bound").stdout
            lines = dict(l.split("|", 1) for l in out.splitlines() if "|" in l)
            self.assertIn(str(sleeper.pid), lines["ARGV0"].split())
            self.assertIn(str(sleeper.pid), lines["SCRIPT"].split())
            self.assertEqual(lines["NONE"].strip(), "")
        finally:
            sleeper.kill()
            sleeper.wait()


# AC9: kubectl bodies keyed by case; ${HIT} is a fake value from VALUES.
# "big-hit" puts the value first, then far more than a pipe buffer, so a
# matcher that exits early would break the collector's pipe.
LOG_CASES = {
    "clean": ('echo clean', None),
    "big-hit": ('[[ "$*" == *since-time* ]] && { echo "x $HIT"; head -c 4000000 /dev/zero | tr "\\0" a; echo; return 0; }; echo clean',
                "appears in logs: pod-1"),
    "previous-hit": ('[[ "$*" == *--previous* ]] && { echo "x $HIT"; return 0; }; echo clean', "pod-1(previous)"),
    "read-error": ('[[ "$*" == *since-time* ]] && { echo "forbidden" >&2; return 1; }; echo clean', "pod-1(read)"),
    "previous-absent": ('[[ "$*" == *--previous* ]] && { echo \'previous terminated container "egress" in pod "p" not found\' >&2; return 1; }; echo clean', None),
    "previous-error": ('[[ "$*" == *--previous* ]] && { echo "Unauthorized" >&2; return 1; }; echo clean', "pod-1(previous read)"),
    "pods-error": ('[[ "$*" == *"get pods"* ]] && return 1; echo clean', "Pod list failed"),
    "env-hit": ('echo clean', "env-logs"),
}


@unittest.skipUnless(BASH and HAVE_JQ and HAVE_OPENSSL, "needs bash>=4, jq and openssl")
class LogScanTest(ShellCase):
    def scan(self, case):
        body, _ = LOG_CASES[case]
        values = os.path.join(self.tmp, "values")
        with open(values, "w") as handle:
            handle.write("fake-osep23-a-0011\nfake-osep23-b-2233\n")
        script = r"""
source "$SCRIPT_DIR/verify/credential-bound.sh"
kubectl() { [[ "$*" == *"get pods"* && "$CASE" != pods-error ]] && { echo pod-1; return 0; }; %s; }
mkdir -p "$GEN_DIR"; CB_WORK_DIR="$(mktemp -d "$GEN_DIR/credential-bound.XXXXXX")"
[[ "$CASE" == env-hit ]] && echo "line $HIT" >> "$LOGS_DIR/stage.log"
echo "run log" >> "$WORK/run.log"
cb_log_scan "$VALUES" 2026-01-01T00:00:00Z && echo CLEAN
""" % body
        return self.sourced(script, check=False, EGRESS_INTERCEPTION_MODE="credential-bound", VALUES=values,
                            HIT="fake-osep23-b-2233", CASE=case)

    def test_scan_verdicts(self):
        for case, (_, expected) in LOG_CASES.items():
            with self.subTest(case=case):
                proc = self.scan(case)
                if expected is None:
                    self.assertEqual(proc.returncode, 0, proc.stderr)
                    self.assertIn("CLEAN", proc.stdout)
                else:
                    self.assertEqual(proc.returncode, 1, proc.stdout)
                    self.assertNotIn("CLEAN", proc.stdout)
                    self.assertIn(expected, proc.stderr)
                # verdict only; the collection buffers are gone
                self.assertNotIn("fake-osep23", proc.stdout + proc.stderr)
                gen = os.path.join(self.work, "gen")
                for root, _, files in os.walk(gen):
                    self.assertFalse([f for f in files if f.startswith("log-scan")], root)


# Stage-level runs of the real credential_bound_verify against the fake
# boundary. plan = Fastlet Pod per create order (A, B, candidates...).
STAGE = r"""
source "$SCRIPT_DIR/verify/credential-bound.sh"
osb_api() { "$PY" "$FAKE" osb "$@"; }
server_api() { "$PY" "$FAKE" server "$@"; }
kubectl() { "$PY" "$FAKE" kubectl "$@"; }
docker() { "$PY" "$FAKE" docker "$@"; }
kind_network() { echo kind; }
sleep() { :; }
MITM_CA_FINGERPRINT=abc
credential_bound_verify tpl
printf 'UNVERIFIED|%s\n' "${STAGE_UNVERIFIED[@]+"${STAGE_UNVERIFIED[@]}"}"
"""


# The final PASS line of each AC (intermediate wait_for lines share the prefix).
VERDICT = {"AC2": "AC2: A (no vault yet)", "AC8": "AC8: deny blocks", "AC3": "AC3: same ",
           "AC7": "AC7: mitmdump and egress restarts", "AC4": "AC4: held socket", "AC5": "AC5: last binding removed",
           "AC6": "AC6: source address", "AC9": "AC9: no test credential"}


@unittest.skipUnless(BASH and HAVE_JQ, "needs bash>=4 and jq")
class SourceAddressTest(ShellCase):
    def test_source_address_requires_one_installed_subject_mapping(self):
        mapping = {"map": {"name": "dispatch_v4", "table": "opensandbox-fast-sandbox", "elem": [
            ["10.0.0.2", {"jump": {"target": "subj_s_abc_123"}}],
            ["10.0.0.4", {"jump": {"target": "subj_s_other"}}]]}}
        for case in ("valid", "missing", "ambiguous", "malformed", "exec-failed"):
            with self.subTest(case=case):
                data = json.loads(json.dumps(mapping))
                if case == "missing":
                    data["map"]["elem"] = data["map"]["elem"][1:]
                elif case == "ambiguous":
                    data["map"]["elem"].append(["10.0.0.6", {"jump": {"target": "subj_s_abc_123"}}])
                path = os.path.join(self.tmp, "map.json")
                with open(path, "w") as handle:
                    handle.write("invalid" if case == "malformed" else json.dumps({"nftables": [data]}))
                proc = self.sourced(r'''
source "$SCRIPT_DIR/verify/credential-bound.sh"
cb_placement() { CB_POD_NAME=fastlet-0; }
cb_sandbox_uid() { echo abc-123; }
kubectl() { [[ "$CASE" != exec-failed ]] && cat "$MAP_FILE"; }
cb_source_ip candidate
''', check=False, MAP_FILE=path, CASE=case)
                if case == "valid":
                    self.assertEqual((proc.returncode, proc.stdout), (0, "10.0.0.2\n"))
                else:
                    self.assertNotEqual(proc.returncode, 0)
                    self.assertEqual(proc.stdout, "")


@unittest.skipUnless(BASH and HAVE_JQ and HAVE_OPENSSL, "needs bash>=4, jq and openssl")
class StageFlowTest(ShellCase):
    def stage(self, plan, **extra):
        self.tearDown(); self.setUp()  # fresh fixture per run (subtests)
        ca_dir = os.path.join(self.work, "mitm-ca")
        os.makedirs(ca_dir)
        ca, leaf, key = make_pki(self.tmp, "stage")
        for src, name in ((ca, "tls.crt"), (leaf, "echo.crt"), (key, "echo.key")):
            shutil.copy(src, os.path.join(ca_dir, name))
        state = os.path.join(self.tmp, "fake.json")
        mode = extra.pop("mode", "credential-bound")
        with open(state, "w") as handle:
            json.dump(dict(plan=plan, **extra), handle)
        proc = self.sourced(STAGE, check=False, EGRESS_INTERCEPTION_MODE=mode, PY=sys.executable,
                            FAKE=FAKE_PY, FAKE_STATE=state, ORIGIN_LEAF=der_sha256(leaf))
        return proc, self.calls_made().splitlines()

    def test_default_runs_the_real_verifier(self):
        proc, events = self.stage(["p1", "p1", "p1@reuse"], mode="")
        self.assert_passes(proc, *VERDICT)
        self.assertTrue(any("create" in event for event in events))

    def assert_passes(self, proc, *acs):
        self.assertEqual(proc.returncode, 0, proc.stderr[-3000:])
        for ac in acs:
            self.assertIn("PASS\x1b[0m " + VERDICT[ac], proc.stderr)

    def test_happy_path_and_bound_predecessor_order(self):
        proc, events = self.stage(["p1", "p1", "p1@reuse"])
        self.assert_passes(proc, "AC2", "AC8", "AC3", "AC7", "AC4", "AC5", "AC6", "AC9")
        self.assertIn("UNVERIFIED|\n", proc.stdout)
        # the killed predecessor was bound at kill time, and its last probe
        # before the kill was a MITM-injected request carrying its own value
        kill = next(i for i, e in enumerate(events) if e.startswith("kill ") and "bound=1" in e)
        pred = events[kill].split()[1]
        bound_at = max(i for i, e in enumerate(events[:kill]) if e.startswith("vault POST %s " % pred))
        last_probe = [e for e in events[bound_at:kill] if e.startswith("probe %s " % pred)][-1]
        self.assertIn(" injected:sha256:", last_probe)
        self.assertFalse(any(e.startswith("vault PATCH %s " % pred) and "bound=0" in e for e in events[bound_at:kill]))
        self.assertEqual(sum(e.startswith("kill ") for e in events[:kill]), 0)  # first kill of the stage

    def test_b_is_recreated_until_it_shares_a_s_pod(self):
        proc, events = self.stage(["p1", "p2", "p1", "p1@reuse"])
        self.assertIn("kill sbx-2 bound=0", events)
        self.assertTrue(any(e.startswith("probe sbx-3 ac3-b-") and e.endswith(" passthrough") for e in events))
        self.assertFalse(any(e.startswith("probe sbx-2 ac") for e in events))
        self.assert_passes(proc, "AC3", "AC6")

    def test_ac3_needs_one_live_fastlet_pod(self):
        for name, plan, extra, reason in (
                ("never-colocated", ["p1"] + ["p2"] * 6, {}, "never landed on the same Fastlet Pod"),
                ("pod-rebuilt", ["p1", "p1"], {"rebuild_on": "vault POST sbx-1"}, "AC3: A and B are no longer")):
            with self.subTest(name):
                proc, _ = self.stage(plan, **extra)
                self.assertEqual(proc.returncode, 1, proc.stderr[-2000:])
                self.assertIn(reason, proc.stderr)
                self.assertNotIn("PASS\x1b[0m " + VERDICT["AC3"], proc.stderr)

    def test_ac6_only_counts_same_pod_and_address(self):
        for name, candidates in (("same-ip-other-pod", ["p2@reuse"] * 4),
                                 ("unknown-placement", ["?@reuse"] * 4),
                                 ("same-pod-other-ip", ["p1"] * 4)):
            with self.subTest(name):
                proc, _ = self.stage(["p1", "p1"] + candidates)
                self.assert_passes(proc, "AC3", "AC9")
                self.assertNotIn("PASS\x1b[0m " + VERDICT["AC6"], proc.stderr)
                self.assertIn("UNVERIFIED|NOT_RUN: AC6 source-IP reuse", proc.stdout)

    def test_ac6_retains_misses_until_reuse_then_cleans_every_candidate(self):
        proc, events = self.stage(["p1", "p1", "p2", "p1", "p1@reuse"])
        self.assert_passes(proc, "AC6", "AC9")
        reused = next(i for i, event in enumerate(events) if event.startswith("probe sbx-5 ac6-3"))
        for sid in ("sbx-3", "sbx-4", "sbx-5"):
            kills = [i for i, event in enumerate(events) if event.startswith("kill " + sid + " ")]
            self.assertEqual(len(kills), 1, events)
            self.assertGreater(kills[0], reused, "a miss was released before the search finished")

    def test_ac6_same_baked_guest_ip_is_not_slot_reuse(self):
        proc, _ = self.stage(["p1", "p1"] + ["p1"] * 4, guest_ip="172.30.0.3")
        self.assert_passes(proc, "AC3", "AC9")
        self.assertNotIn("PASS\x1b[0m " + VERDICT["AC6"], proc.stderr)
        self.assertIn("UNVERIFIED|NOT_RUN: AC6 source-IP reuse", proc.stdout)

    def assert_fails_at_first_evidence(self, proc, events, tag_prefix, reason):
        self.assertEqual(proc.returncode, 1, proc.stderr[-3000:])
        self.assertIn(reason, proc.stderr)
        self.assertNotRegex(proc.stderr.split("FAIL\x1b[0m ", 1)[1].splitlines()[0], r"\(after \d+ attempts")
        # the faulted probe is the last probe of the stage: nothing retried it
        fault = next(i for i, e in enumerate(events) if e.startswith("fault " + tag_prefix))
        probes = [e for e in events[fault + 1:] if e.startswith("probe ")]
        self.assertEqual(len(probes), 1, events[fault:])
        self.assertIn(" %s" % events[fault].split()[1], probes[0])

    def test_ac6_contradicting_evidence_is_never_retried_away(self):
        # A credential or MITM leaf on the candidate fails at once, even when
        # the next probe would pass through; only evidence-free failures retry.
        for name, faults, reason in (
                ("one-predecessor-credential", {"ac6-1": ["leak"]}, "AC6: candidate"),
                ("persistent-predecessor-credential", {"ac6-1": ["leak"] * 40}, "AC6: candidate"),
                ("mitm-without-credential", {"ac6-1": ["mitm"]}, "AC6: candidate")):
            with self.subTest(name):
                proc, events = self.stage(["p1", "p1", "p1@reuse"], faults=faults)
                self.assert_fails_at_first_evidence(proc, events, "ac6-1", reason)
                self.assertIn("contradicting evidence", proc.stderr)
                self.assertNotIn("PASS\x1b[0m " + VERDICT["AC6"], proc.stderr)
                self.assertNotIn("fake-osep23", proc.stdout + proc.stderr)
        proc, events = self.stage(["p1", "p1", "p1@reuse"], faults={"ac6-1": ["refused", "refused"]})
        self.assert_passes(proc, "AC6", "AC9")
        self.assertEqual(len([e for e in events if e.startswith("fault ac6-1")]), 2)

    def test_removal_retries_missing_leaf_but_rejects_mitm(self):
        proc, _ = self.stage(["p1", "p1", "p1@reuse"], faults={"ac5-unbound": ["refused"]})
        self.assert_passes(proc, "AC5", "AC6", "AC9")
        proc, events = self.stage(["p1", "p1", "p1@reuse"], faults={"ac5-unbound": ["mitm"]})
        self.assert_fails_at_first_evidence(proc, events, "ac5-unbound", "still MITM-terminated")

    def test_isolation_controls_retry_only_evidence_free_failures(self):
        for tag in ("ac3-b", "ac8-control-1"):
            with self.subTest(tag=tag):
                proc, events = self.stage(["p1", "p1", "p1@reuse"], faults={tag: ["exec_error", "refused"]})
                self.assert_passes(proc, "AC3", "AC8", "AC9")
                proc, events = self.stage(["p1", "p1", "p1@reuse"], faults={tag: ["mitm"]})
                self.assert_fails_at_first_evidence(proc, events, tag, "contradicting evidence")
                proc, events = self.stage(["p1", "p1", "p1@reuse"], faults={tag: ["exec_error"] * 31})
                self.assertEqual(proc.returncode, 1, proc.stderr)
                self.assertIn("after 30 attempts", proc.stderr)
                self.assertEqual(sum(e.startswith("fault " + tag) for e in events), 30)

    def test_ac7_cross_subject_leak_during_recovery_fails(self):
        proc, events = self.stage(["p1", "p1", "p1@reuse"], faults={"ac7-mitm-b": ["leak"]})
        self.assert_fails_at_first_evidence(proc, events, "ac7-mitm-b", "AC7: AC3 re-established after the mitmdump")
        self.assertNotIn("PASS\x1b[0m " + VERDICT["AC7"], proc.stderr)

    def test_ac5_rotation_unexpected_credential_fails_at_once(self):
        # A credential other than old/new on A during the rotation wait (e.g.
        # the other bound subject's value) is counter-evidence: it fails at
        # once instead of being retried away by the next clean probe.
        proc, events = self.stage(["p1", "p1", "p1@reuse"], faults={"ac5-rotated": ["leak"]})
        self.assert_fails_at_first_evidence(proc, events, "ac5-rotated",
                                            "AC5: a new connection after the rotation ACK carried an unexpected credential")
        self.assertNotIn("PASS\x1b[0m " + VERDICT["AC5"], proc.stderr)
        self.assertNotIn("fake-osep23", proc.stdout + proc.stderr)

    def test_ac8_request_under_deny_fails_at_once(self):
        # The policy relay acks only after the deny is enforced, so one
        # request that still completes under the deny policy fails the stage
        # immediately; a later denied probe cannot overwrite it.
        proc, events = self.stage(["p1", "p1", "p1@reuse"], faults={"ac8-deny": ["bypass"]})
        self.assert_fails_at_first_evidence(proc, events, "ac8-deny",
                                            "AC8: a request still reached the responder under the deny policy")
        self.assertNotIn("PASS\x1b[0m " + VERDICT["AC8"], proc.stderr)

    def test_ac5_held_decrypted_socket_is_fenced_by_last_binding_removal(self):
        # Legal post-fence outcomes: transport terminated (subject path) or a
        # local 403 + Connection: close that never reached the origin.
        for outcome in ("close", "reject"):
            with self.subTest(outcome):
                proc, events = self.stage(["p1", "p1", "p1@reuse"], fenced_hold=outcome)
                self.assert_passes(proc, "AC5", "AC6", "AC9")
                self.assertIn("PASS\x1b[0m AC5: rotation", proc.stderr)
                self.assertIn("PASS\x1b[0m AC5: last-binding removal fenced the held decrypted socket", proc.stderr)
                hold = next(i for i, e in enumerate(events) if e.startswith("hold sbx-1 hold-a2 "))
                rotated = [e for e in events[:hold] if e.startswith("probe sbx-1 ac5-rotated")][-1]
                # the held socket was proven injected with the rotated value first
                self.assertEqual(events[hold].split()[3], rotated.split()[3])
                self.assertTrue(rotated.split()[3].startswith("injected:sha256:"))
                removal = next(i for i, e in enumerate(events) if e.startswith("vault PATCH sbx-1 ") and "bound=0" in e)
                release = events.index("release sbx-1 hold-a2 fenced-%s" % outcome)
                self.assertLess(hold, removal)
                self.assertLess(removal, release)
                # the original fresh-connection check still follows
                self.assertTrue(any(e.startswith("probe sbx-1 ac5-unbound") and e.endswith(" passthrough")
                                    for e in events[release:]))
        # A held decrypted socket that keeps injecting (or still reaches the
        # origin, or only times out) fails although new connections pass through.
        for outcome, reason in (("inject", "carried a credential"), ("forward", "reached the origin"),
                                ("timeout", "without closure evidence")):
            with self.subTest(outcome):
                proc, events = self.stage(["p1", "p1", "p1@reuse"], fenced_hold=outcome)
                self.assertEqual(proc.returncode, 1, proc.stderr[-3000:])
                self.assertIn("AC5: request 2 on the held decrypted socket", proc.stderr)
                self.assertIn(reason, proc.stderr)
                self.assertNotIn("PASS\x1b[0m " + VERDICT["AC5"], proc.stderr)
                self.assertIn("release sbx-1 hold-a2 fenced-%s" % outcome, events)


@unittest.skipUnless(BASH and HAVE_JQ, "needs bash>=4 and jq")
class GuestDiagnosticsTest(ShellCase):
    def test_guest_stderr_survives_later_probes_and_hold_calls(self):
        out = self.sourced(r'''
source "$SCRIPT_DIR/verify/credential-bound.sh"
CB_GUEST_DIR=/fixture; CB_GUEST_CAFILE=/fake-ca
CB_ORIGIN_IP=127.0.0.1
osb_api() { echo "$DIAG" >&2; echo '{"execution_id":"fixture"}'; }
DIAG=first-probe; cb_guest_once fixture one
DIAG=second-probe; cb_guest_once fixture two
DIAG=hold-start; cb_hold_start fixture hold
DIAG=hold-release; cb_hold_release fixture hold
cat "$LOGS_DIR/cb-guest.err"
''', EGRESS_INTERCEPTION_MODE="credential-bound").stdout
        self.assertEqual(out.splitlines(), ["first-probe", "second-probe", "hold-start", "hold-release"])


# Shell verdicts of verify/credential-bound.sh on real client output.
class ShellVerdictTest(OriginFixture):
    @unittest.skipUnless(BASH and HAVE_JQ, "needs bash>=4 and jq")
    def test_shell_verdicts_on_real_client_output(self):
        res = self.client("once", "--tag", "v").stdout
        leaf = der_sha256(self.leaf)
        script = r'''
source "%s"
%s
source "$SCRIPT_DIR/verify/credential-bound.sh"
CB_RESULT="$(cb_extract "$OUT")"; CB_RC=0
CB_ORIGIN_LEAF="$LEAF"
cb_result_passthrough && echo PASSTHROUGH
cb_result_injected sha256:00 || echo NOT-INJECTED
cb_result_bound_leaf || echo ORIGIN-LEAF
CB_ORIGIN_LEAF=deadbeef
cb_result_passthrough || echo NOT-PASSTHROUGH-OTHER-LEAF
cb_result_bound_leaf && echo BOUND-LEAF
CB_RC=3; CB_ORIGIN_LEAF="$LEAF"
cb_result_passthrough || echo RC-NONZERO-REJECTED
r="$CB_RESULT"
cb_hold_same_socket "$r" "$r" && echo SAME
cb_hold_same_socket "$r" "$(printf '%%s' "$r" | jq -c '.local_port += 1')" || echo DIFFERENT
cb_hold_closed_with_evidence '{"error":{"kind":"reset"}}' && echo CLOSED
cb_hold_closed_with_evidence '{"error":{"kind":"timeout"}}' || echo TIMEOUT-NOT-CLOSED
cb_result_summary
CB_RESULT=""; printf 'EMPTY|%%s\n' "$(cb_result_summary)"
''' % (ENV_SH, COMMON_STUBS)
        env = dict(os.environ, OUT=res, LEAF=leaf, EGRESS_INTERCEPTION_MODE="credential-bound",
                   WORK=self.tmp, CALLS=os.path.join(self.tmp, "calls"))
        out = subprocess.run([BASH, "-c", script], capture_output=True, text=True, env=env, check=True).stdout
        for marker in ("PASSTHROUGH", "NOT-INJECTED", "ORIGIN-LEAF", "NOT-PASSTHROUGH-OTHER-LEAF",
                       "BOUND-LEAF", "RC-NONZERO-REJECTED", "SAME", "DIFFERENT", "CLOSED",
                       "TIMEOUT-NOT-CLOSED"):
            self.assertIn(marker, out.split())
        self.assertIn('"leaf":"origin"', out)
        self.assertIn('"cred":"absent"', out)
        self.assertIn('EMPTY|{"ok":null,"connects":null,"leaf":null,"status":null,"cred":null,"error":null}', out)



if __name__ == "__main__":
    unittest.main()
