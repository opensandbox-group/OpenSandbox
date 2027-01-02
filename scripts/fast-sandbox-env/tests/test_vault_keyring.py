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

"""Regression tests for OSEP-0040 default vault encryption wiring in fast-sandbox-env."""

import base64
import json
import os
import re
import shutil
import stat
import subprocess
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
ENV_DIR = os.path.dirname(HERE)
ENV_SH = os.path.join(ENV_DIR, "integration-env.sh")
VAULT_SH = os.path.join(ENV_DIR, "verify", "vault.sh")
PROFILES = ("firecracker-egress-pool", "firecracker-egress-resource-aware-pool")


def _find_bash():
    candidates = [
        os.environ.get("CBV_TEST_BASH"),
        shutil.which("bash"),
        "/opt/homebrew/bin/bash",
        "/usr/local/bin/bash",
        "/bin/bash",
    ]
    for path in candidates:
        if not path or not os.path.exists(path):
            continue
        out = subprocess.run(
            [path, "-c", "echo ${BASH_VERSINFO[0]}"], capture_output=True, text=True
        )
        if out.returncode == 0 and out.stdout.strip().isdigit() and int(out.stdout.strip()) >= 4:
            return path
    return None


BASH = _find_bash()
HAVE_JQ = shutil.which("jq") is not None
HAVE_OPENSSL = shutil.which("openssl") is not None


def _pool_mode(profile: str) -> str:
    return "legacy" if profile == "firecracker-egress-pool" else "resource-aware"


def _extract_functions(path: str, names: tuple[str, ...]) -> dict[str, str]:
    with open(path, encoding="utf-8") as handle:
        text = handle.read()
    extracted = {}
    for name in names:
        matches = re.findall(r"^" + re.escape(name) + r"\(\) \{[^\n]*\n.*?^\}", text, re.M | re.S)
        if len(matches) != 1:
            raise AssertionError(f"expected one definition of {name} in {path}, found {len(matches)}")
        extracted[name] = matches[0]
    return extracted


class VaultKeyringManifestAndSyncTest(unittest.TestCase):
    """Static manifest and helper-sync invariants (run without Bash >= 4)."""

    SYNC_HELPERS = (
        "egress_vault_keyring_matches",
        "egress_vault_sealed_ready",
        "vault_assert_sealed_envelope",
        "vault_local_file_is_sealed",
        "vault_checkpoint_bundle",
        "vault_template_snapshot_bundle",
        "vault_bundle_uploaded",
        "vault_egress_restart_total",
        "vault_keyring_prepare_rotation_step1",
        "vault_keyring_apply_secret",
        "vault_snapshot_ready",
        "vault_snapshot_published",
    )

    def test_pool_manifests_mount_vault_keyring_without_subpath(self):
        try:
            import yaml  # noqa: PLC0415
        except ImportError:
            self.skipTest("PyYAML not installed")
        for profile in PROFILES:
            with self.subTest(profile=profile):
                manifest_path = os.path.join(ENV_DIR, "manifests", "pool", f"{profile}.yaml")
                with open(manifest_path, encoding="utf-8") as handle:
                    doc = yaml.safe_load(handle)
                pod_spec = doc["spec"]["fastletTemplate"]["spec"]
                containers = {c["name"]: c for c in pod_spec["containers"]}

                egress_env = {e["name"]: e.get("value") for e in containers["egress"]["env"]}
                self.assertEqual(
                    egress_env.get("OPENSANDBOX_EGRESS_VAULT_KEYRING_FILE"),
                    "/var/egress/vault-keyring/keyring.json",
                )
                fastlet_env = [e["name"] for e in containers["fastlet"]["env"]]
                self.assertNotIn("OPENSANDBOX_EGRESS_VAULT_KEYRING_FILE", fastlet_env)

                egress_mounts = {m["name"]: m for m in containers["egress"]["volumeMounts"]}
                self.assertIn("vault-keyring", egress_mounts)
                keyring_mount = egress_mounts["vault-keyring"]
                self.assertEqual(keyring_mount["mountPath"], "/var/egress/vault-keyring")
                self.assertIs(keyring_mount.get("readOnly"), True)
                self.assertNotIn(
                    "subPath",
                    keyring_mount,
                    "vault-keyring must be a directory mount so kubelet updates ..data atomically",
                )

                volumes = {v["name"]: v for v in pod_spec["volumes"]}
                self.assertIn("vault-keyring", volumes)
                secret_vol = volumes["vault-keyring"]["secret"]
                self.assertEqual(secret_vol["secretName"], "@VAULT_KEYRING_SECRET@")
                self.assertEqual(secret_vol["defaultMode"], 0o400)

    def test_osep0040_helpers_match_between_integration_env_and_vault_verify(self):
        env_defs = _extract_functions(ENV_SH, self.SYNC_HELPERS)
        vault_defs = _extract_functions(VAULT_SH, self.SYNC_HELPERS)
        self.assertEqual(env_defs, vault_defs)

    def test_vault_verify_waits_for_s3_vault_bundles_before_reading(self):
        for path in (ENV_SH, VAULT_SH):
            with self.subTest(path=os.path.basename(path)):
                with open(path, encoding="utf-8") as handle:
                    text = handle.read()
                self.assertIn(
                    'wait_for "checkpoint vault.json uploaded to $checkpoint_ref" 120 \\\n'
                    '\t\t\tvault_bundle_uploaded vault_checkpoint_bundle "$VERIFY_ID"',
                    text,
                )
                self.assertIn(
                    'wait_for "template snapshot vault.json uploaded to $snap_ref" 120 \\\n'
                    '\t\t\tvault_bundle_uploaded vault_template_snapshot_bundle "$vault_snap_id"',
                    text,
                )

    def test_vault_verify_waits_for_sandbox_running_after_egress_restart(self):
        for path in (ENV_SH, VAULT_SH):
            with self.subTest(path=os.path.basename(path)):
                with open(path, encoding="utf-8") as handle:
                    text = handle.read()
                wait_running = 'wait_for "vault sandbox Running after egress restart" 120 sandbox_running'
                snap_create = 'osb_api snapshot create "$source_id" --name env-vault-seal -o json'
                self.assertIn(wait_running, text)
                self.assertIn(snap_create, text)
                self.assertLess(text.index(wait_running), text.index(snap_create))

    def test_integration_env_wires_vault_keyring_up_and_cleanup(self):
        with open(ENV_SH, encoding="utf-8") as handle:
            text = handle.read()
        self.assertIn('run_stage "vault encryption keyring (OSEP-0040)" vault_keyring_up', text)
        self.assertIn(
            'wait_for "egress vault encryption active on every pool pod (OSEP-0040)" 60 egress_vault_sealed_ready',
            text,
        )
        self.assertIn('"$VAULT_KEYRING_DIR"', text)


@unittest.skipUnless(HAVE_JQ, "jq is required for OSEP-0040 shell helper assertions")
class VaultEnvelopeAndStatusHelperTest(unittest.TestCase):
    """Execute extracted OSEP-0040 shell predicates directly on /bin/bash (Bash 3+ safe)."""

    def _run_extracted(self, names: tuple[str, ...], body: str, **env):
        defs = _extract_functions(ENV_SH, names)
        script = "set -euo pipefail\n" + "\n".join(defs[n] for n in names) + "\n" + body
        full_env = dict(os.environ)
        full_env.update(env)
        return subprocess.run(["/bin/bash", "-c", script], env=full_env, capture_output=True, text=True)

    def test_vault_assert_sealed_envelope_accepts_valid_and_rejects_invalid(self):
        valid_base = {
            "v": 2,
            "format": "opensandbox.vault.sealed.v1",
            "alg": "AES-256-GCM",
            "kid": "pool-kek-v1",
            "scope": "local",
            "wrappedDek": "d3JhcHBlZA==",
            "dekNonce": "MTIzNDU2Nzg5MDEy",
            "nonce": "MTIzNDU2Nzg5MDEy",
            "ciphertext": "Y2lwaGVydGV4dA==",
        }
        for scope in ("local", "checkpoint", "template"):
            env_doc = dict(valid_base, scope=scope)
            with self.subTest(valid_scope=scope):
                proc = self._run_extracted(
                    ("vault_assert_sealed_envelope",),
                    'vault_assert_sealed_envelope "$RAW" "$SCOPE" "pool-kek-v1" "sekrit-vault-e2e"',
                    RAW=json.dumps(env_doc),
                    SCOPE=scope,
                )
                self.assertEqual(proc.returncode, 0, proc.stderr)

        bad_cases = [
            ("empty", ""),
            ("invalid-json", "{not-json"),
            ("plaintext-v1", json.dumps({"v": 1, "credentials": [{"name": "tok", "value": "sekrit-vault-e2e"}]})),
            ("wrong-format", json.dumps(dict(valid_base, format="opensandbox.vault.sealed.v2"))),
            ("wrong-version", json.dumps(dict(valid_base, v=1))),
            ("missing-version", json.dumps({k: v for k, v in valid_base.items() if k != "v"})),
            ("wrong-alg", json.dumps(dict(valid_base, alg="ChaCha20-Poly1305"))),
            ("wrong-scope", json.dumps(dict(valid_base, scope="checkpoint"))),
            ("wrong-kid", json.dumps(dict(valid_base, kid="pool-kek-v2"))),
            ("empty-ciphertext", json.dumps(dict(valid_base, ciphertext=""))),
            ("leaked-secret", json.dumps(dict(valid_base, extra="sekrit-vault-e2e"))),
            ("leaked-credentials-key", json.dumps(dict(valid_base, credentials=[]))),
            ("leaked-header-name", json.dumps(dict(valid_base, extra="X-Api-Key"))),
        ]
        for label, payload in bad_cases:
            with self.subTest(bad_case=label):
                proc = self._run_extracted(
                    ("vault_assert_sealed_envelope",),
                    'vault_assert_sealed_envelope "$RAW" "local" "pool-kek-v1" "sekrit-vault-e2e"',
                    RAW=payload,
                )
                self.assertNotEqual(proc.returncode, 0, f"case {label} unexpectedly passed")

    def test_vault_bundle_uploaded_requires_non_empty_bundle(self):
        body = r'''
reader() {
	case "$MODE" in
		fail) return 1 ;;
		empty) return 0 ;;
		ready) printf '{"v":2}'; return 0 ;;
	esac
}
vault_bundle_uploaded reader sandbox-1
'''
        for mode, expected in (("fail", 1), ("empty", 1), ("ready", 0)):
            with self.subTest(mode=mode):
                proc = self._run_extracted(("vault_bundle_uploaded",), body, MODE=mode)
                self.assertEqual(proc.returncode, expected, proc.stderr)

    def test_egress_vault_keyring_matches_checks_every_pod_and_fails_closed(self):
        good_status = {
            "ready": True,
            "vaultTransfer": True,
            "scopedStateTransfer": True,
            "vaultSealed": True,
            "vaultActiveKid": "pool-kek-v1",
            "vaultKeyIds": ["pool-kek-v1", "pool-kek-v2"],
        }
        good_healthz = {"status": "ok"}

        def run_case(pod_a_status, pod_b_status, pod_a_healthz=good_healthz, pod_b_healthz=good_healthz,
                     want_active="pool-kek-v1", want_present="pool-kek-v2", pods="pod-a pod-b"):
            body = r'''
RESOURCE_NS=opensandbox-dataplane
pool_pods() { printf '%s' "$MOCK_PODS"; }
kubectl() {
	local pod="$4" url="" arg
	for arg in "$@"; do url="$arg"; done
	if [[ "$url" == *"/actions/status" ]]; then
		if [[ "$pod" == "pod-a" ]]; then printf '%s' "$POD_A_STATUS"; else printf '%s' "$POD_B_STATUS"; fi
	else
		if [[ "$pod" == "pod-a" ]]; then printf '%s' "$POD_A_HEALTHZ"; else printf '%s' "$POD_B_HEALTHZ"; fi
	fi
}
egress_vault_keyring_matches "$WANT_ACTIVE" "$WANT_PRESENT"
'''
            return self._run_extracted(
                ("egress_vault_keyring_matches", "egress_vault_sealed_ready"),
                body,
                MOCK_PODS=pods,
                POD_A_STATUS=json.dumps(pod_a_status),
                POD_B_STATUS=json.dumps(pod_b_status),
                POD_A_HEALTHZ=json.dumps(pod_a_healthz),
                POD_B_HEALTHZ=json.dumps(pod_b_healthz),
                WANT_ACTIVE=want_active,
                WANT_PRESENT=want_present,
            )

        self.assertEqual(run_case(good_status, good_status).returncode, 0)
        self.assertNotEqual(run_case(good_status, dict(good_status, vaultSealed=False)).returncode, 0)
        self.assertNotEqual(run_case(good_status, dict(good_status, scopedStateTransfer=False)).returncode, 0)
        self.assertNotEqual(
            run_case(good_status, dict(good_status, vaultActiveKid="pool-kek-v2")).returncode, 0
        )
        self.assertNotEqual(
            run_case(good_status, dict(good_status, vaultKeyIds=["pool-kek-v1"])).returncode, 0
        )
        self.assertNotEqual(
            run_case(good_status, dict(good_status, vaultKeyringReloadError="bad json")).returncode, 0
        )
        self.assertNotEqual(
            run_case(good_status, good_status, pod_b_healthz={"vaultKeyringReloadError": "bad json"}).returncode,
            0,
        )
        self.assertNotEqual(run_case(good_status, good_status, pods="").returncode, 0)

    @unittest.skipUnless(HAVE_OPENSSL, "openssl is required")
    def test_vault_keyring_up_creates_32_byte_key_idempotently_without_logging_secret(self):
        with tempfile.TemporaryDirectory(prefix="fsb-vault-keyring-up-") as tmp:
            stored_b64_path = os.path.join(tmp, "stored-secret.b64")
            keyring_dir = os.path.join(tmp, "vault-keyring")
            body = r'''
RESOURCE_NS=opensandbox-dataplane
VAULT_KEYRING_SECRET=opensandbox-egress-vault-keyring-v1
VAULT_KEYRING_INITIAL_KID=pool-kek-v1
die() { printf 'DIE: %s\n' "$*" >&2; exit 1; }
pass() { printf 'PASS: %s\n' "$*"; }
kubectl() {
	if [[ "$*" == *"create secret generic"* ]]; then
		local src="" arg
		for arg in "$@"; do
			case "$arg" in
				--from-file=keyring.json=*) src="${arg#--from-file=keyring.json=}" ;;
			esac
		done
		base64 < "$src" | tr -d '\n' > "$STORED_B64"
		echo "apiVersion: v1"
		return 0
	fi
	if [[ "$*" == *"apply -f -"* ]]; then
		cat >/dev/null
		return 0
	fi
	if [[ "$*" == *"get secret"* ]]; then
		cat "$STORED_B64"
		return 0
	fi
	return 1
}
vault_keyring_up
first_hash="$(openssl dgst -sha256 "$VAULT_KEYRING_DIR/keyring.json" | awk '{print $NF}')"
vault_keyring_up
second_hash="$(openssl dgst -sha256 "$VAULT_KEYRING_DIR/keyring.json" | awk '{print $NF}')"
printf 'HASH_MATCH=%s\n' "$([[ "$first_hash" == "$second_hash" ]] && echo yes || echo no)"
'''
            proc = self._run_extracted(
                ("vault_keyring_up",),
                body,
                STORED_B64=stored_b64_path,
                VAULT_KEYRING_DIR=keyring_dir,
            )
            self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
            self.assertIn("HASH_MATCH=yes", proc.stdout)

            keyring_path = os.path.join(keyring_dir, "keyring.json")
            self.assertTrue(os.path.exists(keyring_path))
            self.assertEqual(stat.S_IMODE(os.stat(keyring_path).st_mode), 0o600)
            with open(keyring_path, encoding="utf-8") as handle:
                doc = json.load(handle)
            self.assertEqual(doc["activeKid"], "pool-kek-v1")
            raw_b64 = doc["keys"]["pool-kek-v1"]
            self.assertEqual(len(base64.b64decode(raw_b64)), 32)
            # Never leak raw key material into stdout/stderr.
            self.assertNotIn(raw_b64, proc.stdout + proc.stderr)

    def test_vault_keyring_prepare_rotation_step1_bounds_retained_keys(self):
        # Simulate 40 consecutive verifier runs against the same $WORK (well past
        # credentialvault.MaxVaultKeyringKeys == 32) and verify inactive
        # pool-kek-rot-* entries are pruned while active and non-verifier keys stay.
        base_key = base64.b64encode(b"\x11" * 32).decode("ascii")
        extra_key = base64.b64encode(b"\x22" * 32).decode("ascii")
        doc = {
            "activeKid": "pool-kek-v1",
            "keys": {
                "pool-kek-v1": base_key,
                "operator-extra": extra_key,
            },
        }
        for i in range(40):
            next_kid = f"pool-kek-rot-{i:08x}"
            next_key = base64.b64encode(bytes([i + 1]) * 32).decode("ascii")
            prev_active = doc["activeKid"]
            proc = self._run_extracted(
                ("vault_keyring_prepare_rotation_step1",),
                'vault_keyring_prepare_rotation_step1 "$CUR" "$ACTIVE" "$NEXT_KID" "$NEXT_KEY"',
                CUR=json.dumps(doc),
                ACTIVE=prev_active,
                NEXT_KID=next_kid,
                NEXT_KEY=next_key,
            )
            self.assertEqual(proc.returncode, 0, proc.stderr)
            step1 = json.loads(proc.stdout)
            self.assertLessEqual(len(step1["keys"]), 4)
            self.assertIn("pool-kek-v1", step1["keys"])
            self.assertIn("operator-extra", step1["keys"])
            self.assertIn(prev_active, step1["keys"])
            self.assertEqual(step1["keys"][next_kid], next_key)
            # Advance to Step 2 cutover for the next simulated rerun.
            doc = dict(step1, activeKid=next_kid)


@unittest.skipUnless(BASH, "bash >= 4 is required to source integration-env.sh")
class VaultKeyringSourcedTest(unittest.TestCase):
    """Full sourced tests for render_pool and vault_keyring_up on Bash >= 4."""

    def setUp(self):
        self._tmp = tempfile.TemporaryDirectory(prefix="fsb-vault-keyring-test-")
        self.work = self._tmp.name
        os.makedirs(os.path.join(self.work, "logs"), exist_ok=True)

    def tearDown(self):
        self._tmp.cleanup()

    def _run_sourced(self, snippet: str, check: bool = True, **extra_env: str):
        env = {
            k: v
            for k, v in os.environ.items()
            if not k.startswith(("EGRESS_", "POOL_", "OCI_", "WARM_", "VAULT_KEYRING_"))
        }
        env["WORK"] = self.work
        env.update(extra_env)
        cmd = f'set -euo pipefail; source "{ENV_SH}"; now_ms() {{ echo 0; }}; {snippet}'
        proc = subprocess.run([BASH, "-c", cmd], env=env, text=True, capture_output=True)
        if check and proc.returncode != 0:
            self.fail(
                f"bash failed rc={proc.returncode}\nstdout:\n{proc.stdout}\nstderr:\n{proc.stderr}"
            )
        return proc

    def test_render_pool_injects_vault_keyring_for_all_profiles(self):
        try:
            import yaml  # noqa: PLC0415
        except ImportError:
            self.skipTest("PyYAML not installed")
        for profile in PROFILES:
            for secret_name in ("", "custom-vault-kek-v2"):
                with self.subTest(profile=profile, secret_name=secret_name or "default"):
                    extra = {"POOL_MODE": _pool_mode(profile)}
                    if secret_name:
                        extra["VAULT_KEYRING_SECRET"] = secret_name
                    rendered = self._run_sourced(
                        'TEMPLATE_ID=tpl-1; render_pool; cat "$GEN_DIR/$POOL_PROFILE.yaml"',
                        **extra,
                    ).stdout
                    self.assertNotIn("@VAULT_KEYRING_SECRET@", rendered)
                    doc = yaml.safe_load(rendered)
                    pod_spec = doc["spec"]["fastletTemplate"]["spec"]
                    containers = {c["name"]: c for c in pod_spec["containers"]}
                    egress_env = {e["name"]: e.get("value") for e in containers["egress"]["env"]}
                    self.assertEqual(
                        egress_env["OPENSANDBOX_EGRESS_VAULT_KEYRING_FILE"],
                        "/var/egress/vault-keyring/keyring.json",
                    )
                    mounts = {m["name"]: m for m in containers["egress"]["volumeMounts"]}
                    self.assertEqual(mounts["vault-keyring"]["mountPath"], "/var/egress/vault-keyring")
                    self.assertIs(mounts["vault-keyring"]["readOnly"], True)
                    self.assertNotIn("subPath", mounts["vault-keyring"])
                    volumes = {v["name"]: v for v in pod_spec["volumes"]}
                    self.assertEqual(
                        volumes["vault-keyring"]["secret"]["secretName"],
                        secret_name or "opensandbox-egress-vault-keyring-v1",
                    )
                    self.assertEqual(volumes["vault-keyring"]["secret"]["defaultMode"], 0o400)


if __name__ == "__main__":
    unittest.main()
