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

"""Regression tests for OSEP-0037 volumeStore rendering in integration-env.sh."""

import os
import shutil
import subprocess
import tempfile
import unittest

import yaml

ENV_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
ENV_SH = os.path.join(ENV_DIR, "integration-env.sh")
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


def _pool_mode(profile: str) -> str:
    return "legacy" if profile == "firecracker-egress-pool" else "resource-aware"


@unittest.skipUnless(BASH, "bash >= 4 is required to source integration-env.sh")
class VolumeStoreRenderTest(unittest.TestCase):
    def setUp(self):
        self._tmp = tempfile.TemporaryDirectory(prefix="fsb-vol-test-")
        self.work = self._tmp.name
        os.makedirs(os.path.join(self.work, "logs"), exist_ok=True)

    def tearDown(self):
        self._tmp.cleanup()

    def _run_sourced(self, snippet: str, check: bool = True, **extra_env: str):
        env = {
            k: v
            for k, v in os.environ.items()
            if not k.startswith(
                (
                    "EGRESS_",
                    "POOL_",
                    "OCI_",
                    "WARM_",
                    "VOLUME_STORE",
                    "TEMPLATE_PCI_",
                    "XFS_",
                )
            )
        }
        env["WORK"] = self.work
        env.update(extra_env)
        cmd = f'set -euo pipefail; source "{ENV_SH}"; {snippet}'
        proc = subprocess.run(
            [BASH, "-c", cmd],
            env=env,
            text=True,
            capture_output=True,
        )
        if check and proc.returncode != 0:
            self.fail(
                f"bash failed rc={proc.returncode}\nstdout:\n{proc.stdout}\nstderr:\n{proc.stderr}"
            )
        return proc

    def test_volume_store_disabled_keeps_manifests_clean(self):
        for profile in PROFILES:
            out = self._run_sourced(
                'TEMPLATE_ID=tpl-1; render_pool; cat "$GEN_DIR/$POOL_PROFILE.yaml"',
                POOL_MODE=_pool_mode(profile),
                VOLUME_STORE="0",
            ).stdout
            self.assertNotIn("FAST_SANDBOX_VOLUME", out)
            self.assertNotIn("@VOLUME_STORE_", out)
            self.assertNotIn("volume-store-ready", out)

        kind_out = self._run_sourced(
            'render_kind_config; cat "$GEN_DIR/kind-cluster.yaml"',
            VOLUME_STORE="0",
        ).stdout
        self.assertNotIn("@VOLUME_STORE_MOUNT@", kind_out)
        self.assertNotIn("/var/lib/fast-sandbox-volumes", kind_out)

        self._run_sourced("render_server_config", VOLUME_STORE="0", OCI_STACK="0")
        with open(os.path.join(self.work, "gen", "osb-server-config.toml"), encoding="utf-8") as fh:
            toml_text = fh.read()
        self.assertNotIn("template_pci_enabled", toml_text)

    def test_volume_store_hostpath_renders_valid_pool_kind_and_server_config(self):
        for profile in PROFILES:
            rendered = self._run_sourced(
                'TEMPLATE_ID=tpl-1; render_pool; cat "$GEN_DIR/$POOL_PROFILE.yaml"',
                POOL_MODE=_pool_mode(profile),
                VOLUME_STORE="1",
                VOLUME_STORE_DRIVER="posix",
                VOLUME_STORE_MOUNT_PATH="/var/lib/fast-sandbox-volumes/store",
            ).stdout
            doc = yaml.safe_load(rendered)
            pod_spec = doc["spec"]["fastletTemplate"]["spec"]
            containers = {c["name"]: c for c in pod_spec["containers"]}
            fastlet_env = {e["name"]: e["value"] for e in containers["fastlet"]["env"]}
            self.assertEqual(
                fastlet_env["FAST_SANDBOX_VOLUME_MOUNT_PATH"], "/var/lib/fast-sandbox-volumes/store"
            )
            self.assertEqual(fastlet_env["FAST_SANDBOX_VOLUME_DRIVER"], "posix")
            self.assertEqual(fastlet_env["FAST_SANDBOX_VOLUME_DELIVERY_MODE"], "hostpath")
            self.assertNotIn("FAST_SANDBOX_VOLUME_ALLOW_ROOT_DEVICE", fastlet_env)
            self.assertNotIn("FAST_SANDBOX_VOLUME_IO_ENGINE", fastlet_env)

            mounts = {m["name"]: m for m in containers["fastlet"]["volumeMounts"]}
            self.assertEqual(mounts["volume-store"]["mountPath"], "/var/lib/fast-sandbox-volumes")
            self.assertEqual(mounts["volume-store"]["mountPropagation"], "HostToContainer")

            volumes = {v["name"]: v for v in pod_spec["volumes"]}
            self.assertEqual(
                volumes["volume-store"]["hostPath"]["path"], "/var/lib/fast-sandbox-volumes"
            )
            self.assertEqual(pod_spec["nodeSelector"]["fast-sandbox.io/volume-store-ready"], "true")

        # Default hostPath is a sibling mountpoint outside /var/lib/fast-sandbox
        # so CheckVolumeStoreMount sees a dedicated st_dev and mountinfo root "/".
        default_kind_rendered = self._run_sourced(
            'render_kind_config; cat "$GEN_DIR/kind-cluster.yaml"',
            VOLUME_STORE="1",
            VOLUME_STORE_DRIVER="posix",
        ).stdout
        default_kind_doc = yaml.safe_load(default_kind_rendered)
        for node in default_kind_doc["nodes"]:
            mounts = {(m["hostPath"], m["containerPath"]) for m in node["extraMounts"]}
            self.assertIn(
                ("/var/lib/fast-sandbox-volumes", "/var/lib/fast-sandbox-volumes/store"), mounts
            )

        kind_rendered = self._run_sourced(
            'render_kind_config; cat "$GEN_DIR/kind-cluster.yaml"',
            VOLUME_STORE="1",
            VOLUME_STORE_DRIVER="cephfs",
            VOLUME_STORE_HOST_PATH="/mnt/cephfs/fsb-volumes",
            VOLUME_STORE_MOUNT_PATH="/var/lib/fast-sandbox-volumes/store",
        ).stdout
        kind_doc = yaml.safe_load(kind_rendered)
        for node in kind_doc["nodes"]:
            mounts = {(m["hostPath"], m["containerPath"]) for m in node["extraMounts"]}
            self.assertIn(
                ("/mnt/cephfs/fsb-volumes", "/var/lib/fast-sandbox-volumes/store"), mounts
            )

        self._run_sourced("render_server_config", VOLUME_STORE="1", OCI_STACK="0")
        with open(os.path.join(self.work, "gen", "osb-server-config.toml"), encoding="utf-8") as fh:
            toml_text = fh.read()
        self.assertIn("template_pci_enabled = true", toml_text)
        self.assertIn('path = "/var/lib/opensandbox-server/opensandbox.db"', toml_text)

    def test_volume_store_csi_pvc_renders_pvc_without_host_bind(self):
        rendered = self._run_sourced(
            'TEMPLATE_ID=tpl-1; render_pool; cat "$GEN_DIR/$POOL_PROFILE.yaml"',
            POOL_MODE="resource-aware",
            VOLUME_STORE="1",
            VOLUME_STORE_DRIVER="nfs4",
            VOLUME_STORE_EXISTING_CLAIM="nas-rwx-claim",
            VOLUME_STORE_MOUNT_PATH="/var/lib/fast-sandbox/volumes",
        ).stdout
        doc = yaml.safe_load(rendered)
        pod_spec = doc["spec"]["fastletTemplate"]["spec"]
        containers = {c["name"]: c for c in pod_spec["containers"]}
        fastlet_env = {e["name"]: e["value"] for e in containers["fastlet"]["env"]}
        self.assertEqual(fastlet_env["FAST_SANDBOX_VOLUME_DELIVERY_MODE"], "csi-pvc")
        self.assertNotIn("FAST_SANDBOX_VOLUME_ALLOW_ROOT_DEVICE", fastlet_env)
        self.assertNotIn("FAST_SANDBOX_VOLUME_IO_ENGINE", fastlet_env)
        mounts = {m["name"]: m for m in containers["fastlet"]["volumeMounts"]}
        self.assertNotIn("mountPropagation", mounts["volume-store"])
        volumes = {v["name"]: v for v in pod_spec["volumes"]}
        self.assertEqual(
            volumes["volume-store"]["persistentVolumeClaim"]["claimName"], "nas-rwx-claim"
        )

        kind_rendered = self._run_sourced(
            'render_kind_config; cat "$GEN_DIR/kind-cluster.yaml"',
            VOLUME_STORE="1",
            VOLUME_STORE_DRIVER="nfs4",
            VOLUME_STORE_EXISTING_CLAIM="nas-rwx-claim",
        ).stdout
        self.assertNotIn("/var/lib/fast-sandbox/volumes", kind_rendered)

    def test_invalid_volume_store_combinations_rejected(self):
        bad_cases = [
            {"VOLUME_STORE_DRIVER": "bogus"},
            {"VOLUME_STORE_DRIVER": "juicefs", "VOLUME_STORE_EXISTING_CLAIM": "pvc-1"},
            {"VOLUME_STORE_DRIVER": "all", "VOLUME_STORE_EXISTING_CLAIM": "pvc-1"},
            {"VOLUME_STORE_PER_NODE_MOUNT": "maybe"},
            {"VOLUME_STORE_NFS_VERS": "3.0"},
        ]
        for env_vars in bad_cases:
            with self.subTest(env_vars=env_vars):
                proc = self._run_sourced("true", check=False, **env_vars)
                self.assertNotEqual(proc.returncode, 0)

    def test_self_hosted_nfs4_renders_per_node_host_to_container_kind_and_pool(self):
        kind_rendered = self._run_sourced(
            'render_kind_config; cat "$GEN_DIR/kind-cluster.yaml"',
            VOLUME_STORE="1",
            VOLUME_STORE_DRIVER="nfs4",
            VOLUME_STORE_HOST_PATH="/var/lib/fast-sandbox-volumes",
        ).stdout
        kind_doc = yaml.safe_load(kind_rendered)
        nodes_by_role = {n["role"]: n for n in kind_doc["nodes"]}
        self.assertEqual(set(nodes_by_role.keys()), {"control-plane", "worker"})
        for role in ("control-plane", "worker"):
            vol_mounts = [
                m
                for m in nodes_by_role[role]["extraMounts"]
                if m["containerPath"] == "/var/lib/fast-sandbox-volumes"
            ]
            self.assertEqual(len(vol_mounts), 1)
            self.assertEqual(vol_mounts[0]["hostPath"], f"/var/lib/fast-sandbox-volumes/{role}")
            self.assertEqual(vol_mounts[0]["propagation"], "HostToContainer")

        for profile in PROFILES:
            pool_rendered = self._run_sourced(
                'TEMPLATE_ID=tpl-1; render_pool; cat "$GEN_DIR/$POOL_PROFILE.yaml"',
                POOL_MODE=_pool_mode(profile),
                VOLUME_STORE="1",
                VOLUME_STORE_DRIVER="nfs4",
            ).stdout
            doc = yaml.safe_load(pool_rendered)
            pod_spec = doc["spec"]["fastletTemplate"]["spec"]
            containers = {c["name"]: c for c in pod_spec["containers"]}
            fastlet_env = {e["name"]: e["value"] for e in containers["fastlet"]["env"]}
            self.assertEqual(
                fastlet_env["FAST_SANDBOX_VOLUME_MOUNT_PATH"], "/var/lib/fast-sandbox-volumes/store"
            )
            self.assertEqual(fastlet_env["FAST_SANDBOX_VOLUME_DRIVER"], "nfs4")
            self.assertEqual(fastlet_env["FAST_SANDBOX_VOLUME_DELIVERY_MODE"], "hostpath")
            mounts = {m["name"]: m for m in containers["fastlet"]["volumeMounts"]}
            self.assertEqual(
                mounts["volume-store"]["mountPath"], "/var/lib/fast-sandbox-volumes"
            )
            self.assertEqual(mounts["volume-store"]["mountPropagation"], "HostToContainer")
            volumes = {v["name"]: v for v in pod_spec["volumes"]}
            self.assertEqual(
                volumes["volume-store"]["hostPath"]["path"], "/var/lib/fast-sandbox-volumes"
            )

    def test_nfs4_mount_options_and_exports_generation(self):
        cases = [
            ("4.0", "", "vers=4.0,hard,timeo=600,retrans=2"),
            ("4.1", "", "vers=4.1,hard,timeo=600,retrans=2"),
            ("4.2", "", "vers=4.2,hard,timeo=600,retrans=2"),
            ("3", "", "vers=3,nolock,hard,timeo=600,retrans=2"),
            ("4.0", "nocto", "vers=4.0,hard,timeo=600,retrans=2,nocto"),
            (
                "4.0",
                "local_lock=all",
                "vers=4.0,hard,timeo=600,retrans=2,local_lock=all",
            ),
        ]
        for vers, extra, expected in cases:
            with self.subTest(vers=vers, extra=extra):
                out = self._run_sourced(
                    f'volume_store_nfs4_mount_opts "{vers}" "{extra}"',
                    VOLUME_STORE="1",
                    VOLUME_STORE_DRIVER="nfs4",
                ).stdout
                self.assertEqual(out, expected)

        cp_addr = self._run_sourced(
            'volume_store_nfs4_server_addr "control-plane"',
            VOLUME_STORE="1",
            VOLUME_STORE_DRIVER="nfs4",
        ).stdout
        worker_addr = self._run_sourced(
            'volume_store_nfs4_server_addr "worker"',
            VOLUME_STORE="1",
            VOLUME_STORE_DRIVER="nfs4",
        ).stdout
        self.assertEqual(cp_addr, "127.0.0.1")
        self.assertEqual(worker_addr, "198.18.37.1")

        exports = self._run_sourced(
            "volume_store_nfs4_exports_line",
            VOLUME_STORE="1",
            VOLUME_STORE_DRIVER="nfs4",
            VOLUME_STORE_NFS_EXPORT_PATH="/var/lib/fast-sandbox-nfs-export",
            VOLUME_STORE_NFS_FSID="3701",
        ).stdout.strip()
        self.assertEqual(
            exports,
            "/var/lib/fast-sandbox-nfs-export "
            "127.0.0.1(rw,sync,no_root_squash,no_subtree_check,fsid=3701) "
            "198.18.37.2(rw,sync,no_root_squash,no_subtree_check,fsid=3701)",
        )

    def test_nfs4_client_isolation_check_handles_legacy_and_modern_nfsd_info(self):
        # Linux 5.4/5.10 kernels omit the `status:` line in /proc/fs/nfsd/clients/*/info.
        legacy_dir = os.path.join(self.work, "nfsd-clients-legacy")
        os.makedirs(os.path.join(legacy_dir, "1"), exist_ok=True)
        os.makedirs(os.path.join(legacy_dir, "2"), exist_ok=True)
        with open(os.path.join(legacy_dir, "1", "info"), "w", encoding="utf-8") as fh:
            fh.write(
                'clientid: 0x1111\n'
                'address: "127.0.0.1:801"\n'
                'name: "Linux NFSv4.1 host-a"\n'
                'minor version: 1\n'
            )
        with open(os.path.join(legacy_dir, "2", "info"), "w", encoding="utf-8") as fh:
            fh.write(
                'clientid: 0x2222\n'
                'address: "198.18.37.2:802"\n'
                'name: "Linux NFSv4.1 fast-sandbox-env-worker/host-a"\n'
                'minor version: 1\n'
            )
        out = self._run_sourced(
            f'volume_store_nfs4_check_clients_dir "4.1" "{legacy_dir}"',
            VOLUME_STORE="1",
            VOLUME_STORE_DRIVER="nfs4",
        ).stdout
        self.assertIn("control-plane clid=0x1111", out)
        self.assertIn("worker clid=0x2222", out)
        self.assertIn("fast-sandbox-env-worker", out)

        # Linux 5.15+ includes `status:` — unconfirmed/courtesy clients and other
        # minor versions are ignored, while confirmed IPv4-mapped entries match.
        modern_dir = os.path.join(self.work, "nfsd-clients-modern")
        for idx, body in (
            (
                "1",
                'clientid: 0xaaaa\n'
                'address: "[::ffff:127.0.0.1]:801"\n'
                'status: confirmed\n'
                'name: "Linux NFSv4.1 host-a"\n'
                'minor version: 1\n',
            ),
            (
                "2",
                'clientid: 0xbbbb\n'
                'address: "[::ffff:198.18.37.2]:802"\n'
                'status: confirmed\n'
                'name: "Linux NFSv4.1 fast-sandbox-env-worker/host-a"\n'
                'minor version: 1\n',
            ),
            (
                "3",
                'clientid: 0xcccc\n'
                'address: "198.18.37.2:803"\n'
                'status: courtesy\n'
                'name: "Linux NFSv4.1 fast-sandbox-env-worker/host-a"\n'
                'minor version: 1\n',
            ),
            (
                "4",
                'clientid: 0xdddd\n'
                'address: "127.0.0.1:804"\n'
                'status: unconfirmed\n'
                'name: "Linux NFSv4.1 host-a"\n'
                'minor version: 1\n',
            ),
            (
                "5",
                'clientid: 0xeeee\n'
                'address: "127.0.0.1:805"\n'
                'status: confirmed\n'
                'name: "Linux NFSv4.0 host-a/127.0.0.1"\n'
                'minor version: 0\n',
            ),
        ):
            os.makedirs(os.path.join(modern_dir, idx), exist_ok=True)
            with open(os.path.join(modern_dir, idx, "info"), "w", encoding="utf-8") as fh:
                fh.write(body)
        out_modern = self._run_sourced(
            f'volume_store_nfs4_check_clients_dir "4.1" "{modern_dir}"',
            VOLUME_STORE="1",
            VOLUME_STORE_DRIVER="nfs4",
        ).stdout
        self.assertIn("control-plane clid=0xaaaa", out_modern)
        self.assertIn("worker clid=0xbbbb", out_modern)

        # Duplicate confirmed entries for the same node fail the strict 1-match check.
        os.makedirs(os.path.join(modern_dir, "6"), exist_ok=True)
        with open(os.path.join(modern_dir, "6", "info"), "w", encoding="utf-8") as fh:
            fh.write(
                'clientid: 0xffff\n'
                'address: "198.18.37.2:806"\n'
                'status: confirmed\n'
                'name: "Linux NFSv4.1 fast-sandbox-env-worker/host-a"\n'
                'minor version: 1\n'
            )
        dup_proc = self._run_sourced(
            f'volume_store_nfs4_check_clients_dir "4.1" "{modern_dir}"',
            check=False,
            VOLUME_STORE="1",
            VOLUME_STORE_DRIVER="nfs4",
        )
        self.assertNotEqual(dup_proc.returncode, 0)
        self.assertIn("worker matches=2", dup_proc.stderr + dup_proc.stdout)

    def test_nfs4_active_worker_mount_detection(self):
        active_mi = os.path.join(self.work, "mountinfo-active")
        with open(active_mi, "w", encoding="utf-8") as fh:
            fh.write(
                "42 1 0:55 / /var/lib/fast-sandbox-volumes/worker/store rw - "
                "nfs4 198.18.37.1:/var/lib/fast-sandbox-nfs-export rw,vers=4.1\n"
            )
        proc_active = self._run_sourced(
            f'volume_store_nfs4_has_active_worker_mount "{active_mi}"',
            check=False,
            VOLUME_STORE="1",
            VOLUME_STORE_DRIVER="nfs4",
        )
        self.assertEqual(proc_active.returncode, 0)

        clean_mi = os.path.join(self.work, "mountinfo-clean")
        with open(clean_mi, "w", encoding="utf-8") as fh:
            fh.write(
                "41 1 0:54 / /var/lib/fast-sandbox-volumes/control-plane/store rw - "
                "nfs4 127.0.0.1:/var/lib/fast-sandbox-nfs-export rw,vers=4.1\n"
            )
        proc_clean = self._run_sourced(
            f'volume_store_nfs4_has_active_worker_mount "{clean_mi}"',
            check=False,
            VOLUME_STORE="1",
            VOLUME_STORE_DRIVER="nfs4",
        )
        self.assertNotEqual(proc_clean.returncode, 0)

    def test_per_node_mount_path_colliding_with_stateroot_is_rejected(self):
        proc = self._run_sourced(
            "render_kind_config",
            check=False,
            VOLUME_STORE="1",
            VOLUME_STORE_DRIVER="nfs4",
            VOLUME_STORE_MOUNT_PATH="/var/lib/fast-sandbox/volumes",
        )
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("collides with root or StateRoot", proc.stderr + proc.stdout)

    def test_self_hosted_juicefs_renders_per_node_host_to_container_kind_and_pool(self):
        kind_rendered = self._run_sourced(
            'render_kind_config; cat "$GEN_DIR/kind-cluster.yaml"',
            VOLUME_STORE="1",
            VOLUME_STORE_DRIVER="juicefs",
            VOLUME_STORE_HOST_PATH="/var/lib/fast-sandbox-volumes",
        ).stdout
        kind_doc = yaml.safe_load(kind_rendered)
        nodes_by_role = {n["role"]: n for n in kind_doc["nodes"]}
        self.assertEqual(set(nodes_by_role.keys()), {"control-plane", "worker"})
        for role in ("control-plane", "worker"):
            vol_mounts = [
                m
                for m in nodes_by_role[role]["extraMounts"]
                if m["containerPath"] == "/var/lib/fast-sandbox-volumes"
            ]
            self.assertEqual(len(vol_mounts), 1)
            self.assertEqual(vol_mounts[0]["hostPath"], f"/var/lib/fast-sandbox-volumes/{role}")
            self.assertEqual(vol_mounts[0]["propagation"], "HostToContainer")

        for profile in PROFILES:
            pool_rendered = self._run_sourced(
                'TEMPLATE_ID=tpl-1; render_pool; cat "$GEN_DIR/$POOL_PROFILE.yaml"',
                POOL_MODE=_pool_mode(profile),
                VOLUME_STORE="1",
                VOLUME_STORE_DRIVER="juicefs",
            ).stdout
            doc = yaml.safe_load(pool_rendered)
            pod_spec = doc["spec"]["fastletTemplate"]["spec"]
            containers = {c["name"]: c for c in pod_spec["containers"]}
            fastlet_env = {e["name"]: e["value"] for e in containers["fastlet"]["env"]}
            self.assertEqual(
                fastlet_env["FAST_SANDBOX_VOLUME_MOUNT_PATH"], "/var/lib/fast-sandbox-volumes/store"
            )
            self.assertEqual(fastlet_env["FAST_SANDBOX_VOLUME_DRIVER"], "juicefs")
            self.assertEqual(fastlet_env["FAST_SANDBOX_VOLUME_DELIVERY_MODE"], "hostpath")
            mounts = {m["name"]: m for m in containers["fastlet"]["volumeMounts"]}
            self.assertEqual(
                mounts["volume-store"]["mountPath"], "/var/lib/fast-sandbox-volumes"
            )
            self.assertEqual(mounts["volume-store"]["mountPropagation"], "HostToContainer")

    def test_juicefs_mount_args_generation(self):
        default_args = self._run_sourced(
            'volume_store_juicefs_mount_args "/tmp/jfs-cache/worker" "0" "0" "/tmp/jfs.log"',
            VOLUME_STORE="1",
            VOLUME_STORE_DRIVER="juicefs",
        ).stdout.splitlines()
        self.assertIn("--cache-dir=/tmp/jfs-cache/worker", default_args)
        self.assertIn("--open-cache=0", default_args)
        self.assertNotIn("--writeback", default_args)
        self.assertIn("--log=/tmp/jfs.log", default_args)
        self.assertEqual(default_args[-2:], ["-o", "allow_other"])

        wb_args = self._run_sourced(
            'volume_store_juicefs_mount_args "/tmp/jfs-cache/worker" "0" "1"',
            VOLUME_STORE="1",
            VOLUME_STORE_DRIVER="juicefs",
        ).stdout.splitlines()
        self.assertIn("--writeback", wb_args)
        self.assertIn("--open-cache=0", wb_args)

        oc_args = self._run_sourced(
            'volume_store_juicefs_mount_args "/tmp/jfs-cache/worker" "5" "0"',
            VOLUME_STORE="1",
            VOLUME_STORE_DRIVER="juicefs",
        ).stdout.splitlines()
        self.assertIn("--open-cache=5", oc_args)
        self.assertNotIn("--open-cache=0", oc_args)
        self.assertNotIn("--writeback", oc_args)

    def test_all_matrix_renders_per_node_mounts_and_tracks_active_driver(self):
        kind_rendered = self._run_sourced(
            'render_kind_config; cat "$GEN_DIR/kind-cluster.yaml"',
            VOLUME_STORE="1",
            VOLUME_STORE_DRIVER="all",
            VOLUME_STORE_HOST_PATH="/var/lib/fast-sandbox-volumes",
        ).stdout
        kind_doc = yaml.safe_load(kind_rendered)
        nodes_by_role = {n["role"]: n for n in kind_doc["nodes"]}
        for role in ("control-plane", "worker"):
            vol_mounts = [
                m
                for m in nodes_by_role[role]["extraMounts"]
                if m["containerPath"] == "/var/lib/fast-sandbox-volumes"
            ]
            self.assertEqual(len(vol_mounts), 1)
            self.assertEqual(vol_mounts[0]["hostPath"], f"/var/lib/fast-sandbox-volumes/{role}")
            self.assertEqual(vol_mounts[0]["propagation"], "HostToContainer")

        # Initial `up` starts on posix (concrete runtime driver, never literal "all").
        pool_initial = self._run_sourced(
            'TEMPLATE_ID=tpl-1; render_pool; cat "$GEN_DIR/$POOL_PROFILE.yaml"',
            POOL_MODE="resource-aware",
            VOLUME_STORE="1",
            VOLUME_STORE_DRIVER="all",
        ).stdout
        doc_initial = yaml.safe_load(pool_initial)
        fastlet_env = {
            e["name"]: e["value"]
            for e in doc_initial["spec"]["fastletTemplate"]["spec"]["containers"][0]["env"]
        }
        self.assertEqual(fastlet_env["FAST_SANDBOX_VOLUME_DRIVER"], "posix")
        self.assertEqual(
            fastlet_env["FAST_SANDBOX_VOLUME_MOUNT_PATH"], "/var/lib/fast-sandbox-volumes/store"
        )

        # After hot-switching persists activeDriver=juicefs, subsequent CLI stages
        # (such as verify-egress-mode) resolve the live active driver automatically.
        with open(os.path.join(self.work, "volume-store"), "w", encoding="utf-8") as fh:
            fh.write("driver=all\nactiveDriver=juicefs\nperNode=1\n")
        pool_after = self._run_sourced(
            'TEMPLATE_ID=tpl-1; render_pool; cat "$GEN_DIR/$POOL_PROFILE.yaml"',
            POOL_MODE="resource-aware",
            VOLUME_STORE="1",
            VOLUME_STORE_DRIVER="all",
        ).stdout
        doc_after = yaml.safe_load(pool_after)
        fastlet_env_after = {
            e["name"]: e["value"]
            for e in doc_after["spec"]["fastletTemplate"]["spec"]["containers"][0]["env"]
        }
        self.assertEqual(fastlet_env_after["FAST_SANDBOX_VOLUME_DRIVER"], "juicefs")


if __name__ == "__main__":
    unittest.main()
