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

"""Verify the opt-in worker renders an explicit runtime and watch scope."""

import unittest
from pathlib import Path

import yaml

from test_snapshot_metadata import render


class CheckpointAgentChartTests(unittest.TestCase):
    def test_controller_defaults_runtime_evidence_namespace_to_its_pod_namespace(self):
        for extra in ([], [{"name": "EXAMPLE_OPTION", "value": "retained"}]):
            with self.subTest(extra=extra):
                result = render({"extraEnv": extra}, "opensandbox-controller")
                self.assertEqual(result.returncode, 0, result.stderr)
                manager = next(o for o in yaml.safe_load_all(result.stdout)
                               if o and o["kind"] == "Deployment")
                env = manager["spec"]["template"]["spec"]["containers"][0].get("env", [])
                namespace = [e for e in env if e["name"] == "POD_NAMESPACE"]
                self.assertEqual(len(namespace), 1)
                self.assertEqual(namespace[0]["valueFrom"]["fieldRef"]["fieldPath"], "metadata.namespace")
                for entry in extra:
                    self.assertIn(entry, env)

    def test_controller_preserves_explicit_evidence_namespace_without_duplicate_env(self):
        explicit = {"name": "POD_NAMESPACE", "value": "separate-runtime-evidence"}
        result = render({"extraEnv": [explicit]}, "opensandbox-controller")
        self.assertEqual(result.returncode, 0, result.stderr)
        manager = next(o for o in yaml.safe_load_all(result.stdout)
                       if o and o["kind"] == "Deployment")
        env = manager["spec"]["template"]["spec"]["containers"][0]["env"]
        self.assertEqual([e for e in env if e["name"] == "POD_NAMESPACE"], [explicit])

    def test_runtime_fingerprint_schema_matches_generated_crd(self):
        result = render({}, "opensandbox-controller")
        self.assertEqual(result.returncode, 0, result.stderr)
        objects = [obj for obj in yaml.safe_load_all(result.stdout) if obj]
        crd = next(obj for obj in objects if obj["kind"] == "CustomResourceDefinition"
                   and obj["metadata"]["name"] == "sandboxsnapshots.sandbox.opensandbox.io")
        generated = yaml.safe_load((Path(__file__).resolve().parents[2] /
                                   "config/crd/bases/sandbox.opensandbox.io_sandboxsnapshots.yaml")
                                  .read_text(encoding="utf-8"))
        def fingerprint_schema(document):
            return document["spec"]["versions"][0]["schema"]["openAPIV3Schema"]["properties"]["status"]["properties"]["runtimeFingerprint"]
        self.assertEqual(fingerprint_schema(crd), fingerprint_schema(generated))

    def test_enabled_requires_explicit_runtime_classes(self):
        result = render({"checkpointAgent": {"enabled": True}}, "opensandbox-controller")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("checkpointAgent.runtimeClassAllowList", result.stderr)

    def test_worker_uses_canonical_socket_and_explicit_watch_scope(self):
        result = render({"checkpointAgent": {
            "enabled": True,
            "runtimeClassAllowList": ["kata-fc-restore-canary"],
            "watchNamespace": "vm-canary",
        }}, "opensandbox-controller")
        self.assertEqual(result.returncode, 0, result.stderr)
        objects = [obj for obj in yaml.safe_load_all(result.stdout) if obj]
        worker = next(obj for obj in objects if obj["kind"] == "DaemonSet")
        container = worker["spec"]["template"]["spec"]["containers"][0]
        self.assertIn("--containerd-socket=/run/containerd/containerd.sock", container["args"])
        self.assertIn("--state-dir=/run/containerd", container["args"])
        self.assertIn("--runtime-class-allow-list=kata-fc-restore-canary", container["args"])
        self.assertIn("--watch-namespace=vm-canary", container["args"])

    def test_worker_renders_expected_runtime_binding(self):
        result = render({"checkpointAgent": {
            "enabled": True,
            "runtimeClassAllowList": ["kata-fc-restore-canary"],
            "runtimeHandler": "kata-fc-restore-canary",
            "kataShimPath": "/opt/kata/bin/containerd-shim-kata-v2",
            "runtimeSnapshotter": "devmapper",
            "runtimeSandboxer": "podsandbox",
            "containerdNamespace": "k8s.io",
        }}, "opensandbox-controller")
        self.assertEqual(result.returncode, 0, result.stderr)
        objects = [obj for obj in yaml.safe_load_all(result.stdout) if obj]
        worker = next(obj for obj in objects if obj["kind"] == "DaemonSet")
        container = worker["spec"]["template"]["spec"]["containers"][0]
        env = {item["name"]: item["value"] for item in container["env"] if "value" in item}
        self.assertEqual(env["RUNTIME_HANDLER"], "kata-fc-restore-canary")
        self.assertEqual(env["RUNTIME_TYPE"], "io.containerd.kata.v2")
        self.assertEqual(env["KATA_SHIM_PATH"], "/opt/kata/bin/containerd-shim-kata-v2")
        self.assertEqual(env["RUNTIME_SNAPSHOTTER"], "devmapper")
        self.assertEqual(env["RUNTIME_SANDBOXER"], "podsandbox")
        self.assertEqual(env["CONTAINERD_NAMESPACE"], "k8s.io")

    def test_worker_mounts_source_kata_state_read_only(self):
        result = render({"checkpointAgent": {
            "enabled": True,
            "runtimeClassAllowList": ["kata-fc-restore-canary"],
        }}, "opensandbox-controller")
        self.assertEqual(result.returncode, 0, result.stderr)
        objects = [obj for obj in yaml.safe_load_all(result.stdout) if obj]
        pod = next(obj for obj in objects if obj["kind"] == "DaemonSet")["spec"]["template"]["spec"]
        mounts = pod["containers"][0]["volumeMounts"]
        mount = next((item for item in mounts if item["mountPath"] == "/run/vc/sbs"), None)
        self.assertIsNotNone(mount, "missing source Kata state mount")
        self.assertTrue(mount["readOnly"])
        volume = next(item for item in pod["volumes"] if item["name"] == mount["name"])
        self.assertEqual(volume["hostPath"], {"path": "/run/vc/sbs", "type": "Directory"})

    def test_namespaced_watch_uses_namespaced_rbac(self):
        result = render({"checkpointAgent": {
            "enabled": True,
            "runtimeClassAllowList": ["kata-fc-restore-canary"],
            "watchNamespace": "vm-canary",
        }}, "opensandbox-controller")
        self.assertEqual(result.returncode, 0, result.stderr)
        objects = [obj for obj in yaml.safe_load_all(result.stdout) if obj]
        self.assertTrue(any(obj["kind"] == "Role" for obj in objects))
        self.assertTrue(any(obj["kind"] == "RoleBinding" for obj in objects))
        cluster_roles = [obj for obj in objects if obj["kind"] == "ClusterRole" and "checkpoint-agent" in obj["metadata"]["name"]]
        self.assertEqual(len(cluster_roles), 1)
        self.assertEqual(cluster_roles[0]["rules"], [{"apiGroups": ["node.k8s.io"],
            "resources": ["runtimeclasses"], "verbs": ["get", "list", "watch"]},
            {"apiGroups": [""], "resources": ["nodes"], "verbs": ["get"]}])
        role = next(obj for obj in objects if obj["kind"] == "Role" and "checkpoint-agent" in obj["metadata"]["name"])
        self.assertEqual(role["metadata"]["namespace"], "vm-canary")

    def test_cleanup_can_read_restore_consumers_without_mutating_them(self):
        result = render({"checkpointAgent": {
            "enabled": True,
            "runtimeClassAllowList": ["kata-fc-restore-canary"],
            "watchNamespace": "vm-canary",
        }}, "opensandbox-controller")
        self.assertEqual(result.returncode, 0, result.stderr)
        role = next(obj for obj in yaml.safe_load_all(result.stdout)
                    if obj and obj["kind"] == "Role" and "checkpoint-agent" in obj["metadata"]["name"])
        rules = [r for r in role["rules"] if "batchsandboxes" in r.get("resources", [])]
        self.assertTrue(rules, "cleanup cannot see restore requests before Pod creation")
        self.assertEqual(set(rules[0]["verbs"]), {"get", "list", "watch"})


    def test_heartbeat_identity_and_namespace_scoped_permissions(self):
        result = render({"namespaceOverride": "runtime-system", "checkpointAgent": {
            "enabled": True, "runtimeClassAllowList": ["kata-fc-restore-canary"],
            "watchNamespace": "vm-canary",
        }}, "opensandbox-controller")
        self.assertEqual(result.returncode, 0, result.stderr)
        objects = [obj for obj in yaml.safe_load_all(result.stdout) if obj]
        worker = next(obj for obj in objects if obj["kind"] == "DaemonSet")
        env = {v["name"]: v for v in worker["spec"]["template"]["spec"]["containers"][0]["env"]}
        for name, path in {"POD_NAME": "metadata.name", "POD_NAMESPACE": "metadata.namespace", "POD_UID": "metadata.uid", "NODE_NAME": "spec.nodeName"}.items():
            self.assertIn(name, env)
            self.assertEqual(env[name]["valueFrom"]["fieldRef"]["fieldPath"], path)
        role = next(obj for obj in objects if obj["kind"] == "Role" and obj["metadata"]["name"].endswith("-checkpoint-agent-heartbeat"))
        self.assertEqual(role["metadata"]["namespace"], "runtime-system")
        self.assertEqual(role["rules"], [
            {"apiGroups": ["coordination.k8s.io"], "resources": ["leases"], "verbs": ["get", "create", "update", "delete"]},
            {"apiGroups": [""], "resources": ["pods"], "verbs": ["get"]},
        ])
        binding = next(obj for obj in objects if obj["kind"] == "RoleBinding" and obj["metadata"]["name"] == role["metadata"]["name"])
        self.assertEqual(binding["metadata"]["namespace"], "runtime-system")
        self.assertEqual(binding["subjects"][0]["namespace"], "runtime-system")
        node_rules = [rule for obj in objects if obj["kind"] == "ClusterRole" and "checkpoint-agent" in obj["metadata"]["name"] for rule in obj["rules"] if "nodes" in rule.get("resources", [])]
        self.assertEqual(node_rules, [{"apiGroups": [""], "resources": ["nodes"], "verbs": ["get"]}])
        controller_rules = [rule for obj in objects if obj["kind"] == "ClusterRole" and "checkpoint-agent" not in obj["metadata"]["name"] for rule in obj["rules"]]
        self.assertTrue(any("runtimeclasses" in rule.get("resources", []) and "get" in rule["verbs"] for rule in controller_rules))
        generated_role = yaml.safe_load((Path(__file__).resolve().parents[2] / "config/rbac/role.yaml").read_text(encoding="utf-8"))
        self.assertTrue(any("runtimeclasses" in rule.get("resources", []) and "get" in rule["verbs"] for rule in generated_role["rules"]))
        for rule in generated_role["rules"]:
            if "nodes" in rule.get("resources", []):
                self.assertLessEqual(set(rule["verbs"]), {"get", "list", "watch"})


if __name__ == "__main__":
    unittest.main()
