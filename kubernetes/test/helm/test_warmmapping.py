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

"""Verify the WarmMapping resource and cleanup reader deployment contract."""

import unittest
import yaml

from test_snapshot_metadata import KUBERNETES, render


class WarmMappingChartTests(unittest.TestCase):
    def test_warm_crd_matches_generated_schema(self):
        result = render({}, "opensandbox-controller")
        self.assertEqual(result.returncode, 0, result.stderr)
        objects = [obj for obj in yaml.safe_load_all(result.stdout) if obj]
        matches = [obj for obj in objects if obj["kind"] == "CustomResourceDefinition"
                   and obj["metadata"]["name"] == "warmmappings.sandbox.opensandbox.io"]
        self.assertEqual(len(matches), 1, "WarmMapping CRD is not installed exactly once")
        generated = yaml.safe_load((KUBERNETES / "config/crd/bases/sandbox.opensandbox.io_warmmappings.yaml").read_text(encoding="utf-8"))
        self.assertEqual(matches[0]["spec"], generated["spec"])
        self.assertEqual(matches[0]["metadata"]["annotations"]["helm.sh/resource-policy"], "keep")

    def test_warm_crd_honors_install_switch(self):
        result = render({"crds": {"install": False}}, "opensandbox-controller")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse(any(obj and obj["kind"] == "CustomResourceDefinition"
                             for obj in yaml.safe_load_all(result.stdout)))

    def test_cleanup_readers_can_list_warm_consumers(self):
        for scope in ("", "test-warm"):
            with self.subTest(scope=scope):
                result = render({"checkpointAgent": {"enabled": True,
                    "runtimeClassAllowList": ["kata-fc-restore-canary"], "watchNamespace": scope}}, "opensandbox-controller")
                self.assertEqual(result.returncode, 0, result.stderr)
                roles = [obj for obj in yaml.safe_load_all(result.stdout) if obj and obj["kind"] in ("Role", "ClusterRole")
                         and any("warmmappings" in rule.get("resources", []) for rule in obj.get("rules", []))]
                self.assertEqual(len(roles), 2)
                for role in roles:
                    rules = [rule for rule in role["rules"] if "warmmappings" in rule.get("resources", []) or "*" in rule.get("resources", [])]
                    self.assertTrue(rules, role["metadata"]["name"] + " cannot list warm consumers")
                    self.assertTrue({"get", "list", "watch"}.issubset(set(rules[0]["verbs"])))

    def test_schema_requires_source_identity_and_has_status_subresource(self):
        generated = yaml.safe_load((KUBERNETES / "config/crd/bases/sandbox.opensandbox.io_warmmappings.yaml").read_text(encoding="utf-8"))
        version = generated["spec"]["versions"][0]
        self.assertEqual(generated["spec"]["scope"], "Namespaced")
        self.assertEqual(version["subresources"], {"status": {}})
        properties = version["schema"]["openAPIV3Schema"]["properties"]
        self.assertEqual(set(properties["spec"]["required"]), {"snapshotName", "nodeName"})
        self.assertEqual(properties["status"]["properties"]["phase"]["enum"], ["Pending", "Ready", "Failed"])
        binding = properties["status"]["properties"]["binding"]
        self.assertEqual(set(binding["required"]), {"snapshotName", "snapshotUID", "snapshotGeneration", "sourceNodeName", "runtimeClassName", "manifestDigest", "artifactDigest", "artifactSizeBytes"})
        self.assertEqual(binding["properties"]["manifestDigest"]["pattern"], "^sha256:[a-f0-9]{64}$")
        self.assertEqual(binding["properties"]["artifactSizeBytes"]["minimum"], 1)

    def test_kustomize_registers_resource(self):
        kustomization = yaml.safe_load((KUBERNETES / "config/crd/kustomization.yaml").read_text(encoding="utf-8"))
        self.assertEqual(kustomization["resources"].count("bases/sandbox.opensandbox.io_warmmappings.yaml"), 1)

    def test_warm_controller_and_agent_can_persist_owned_status_and_finalizers(self):
        for scope in ("", "test-warm"):
            with self.subTest(scope=scope):
                result = render({"checkpointAgent": {"enabled": True,
                    "runtimeClassAllowList": ["kata-fc-restore-canary"], "watchNamespace": scope}}, "opensandbox-controller")
                self.assertEqual(result.returncode, 0, result.stderr)
                roles = [obj for obj in yaml.safe_load_all(result.stdout) if obj and obj["kind"] in ("Role", "ClusterRole")]
                def allowed(role, group, resource, verb):
                    return any(group in rule.get("apiGroups", []) and resource in rule.get("resources", [])
                               and verb in rule.get("verbs", []) for rule in role.get("rules", []))
                agent = next(role for role in roles if role["metadata"]["name"].endswith("-checkpoint-agent"))
                manager = next(role for role in roles if allowed(role, "sandbox.opensandbox.io", "pools", "list"))
                for role in (agent, manager):
                    for resource in ("warmmappings", "warmmappings/status", "warmmappings/finalizers"):
                        self.assertTrue(allowed(role, "sandbox.opensandbox.io", resource, "update"), (role["metadata"]["name"], resource))
                for verb in ("get", "list", "watch"):
                    self.assertTrue(allowed(manager, "", "nodes", verb))
                # RuntimeClasses are cluster-scoped even for a namespaced agent.
                self.assertTrue(any(role["kind"] == "ClusterRole" and allowed(role, "node.k8s.io", "runtimeclasses", "get") for role in roles))
                self.assertFalse(allowed(agent, "sandbox.opensandbox.io", "warmmappings", "delete"))


if __name__ == "__main__":
    unittest.main()


class WarmPublicServerPermissions(unittest.TestCase):
    def test_server_can_read_nodes_and_manage_warm_requests_without_status_writes(self):
        result=render({}, "opensandbox-server")
        self.assertEqual(result.returncode,0,result.stderr)
        roles=[obj for obj in yaml.safe_load_all(result.stdout) if obj and obj['kind']=='ClusterRole']
        rules=[rule for role in roles for rule in role.get('rules',[])]
        def allowed(group,resource,verb):
            return any(group in r.get('apiGroups',[]) and resource in r.get('resources',[]) and verb in r.get('verbs',[]) for r in rules)
        for verb in ('get','list'):
            self.assertTrue(allowed('', 'nodes',verb))
        for verb in ('get','list','create','delete'):
            self.assertTrue(allowed('sandbox.opensandbox.io','warmmappings',verb))
        for verb in ('update','patch'):
            self.assertFalse(allowed('sandbox.opensandbox.io','warmmappings/status',verb))
