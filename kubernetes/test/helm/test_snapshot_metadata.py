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

"""Verify rendered permission scope and generated CRD schema alignment."""

from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

import yaml

KUBERNETES = Path(__file__).resolve().parents[2]


def render(values, chart="opensandbox-server"):
    with tempfile.TemporaryDirectory() as directory:
        path = Path(directory) / "values.yaml"
        path.write_text(yaml.safe_dump(values), encoding="utf-8")
        result = subprocess.run([shutil.which("helm"), "template", "metadata-canary",
                                 str(KUBERNETES / "charts" / chart), "-f", str(path)],
                                text=True, capture_output=True)
    return result


class SnapshotMetadataChartTests(unittest.TestCase):
    def test_default_has_no_metadata_permissions(self):
        result = render({})
        self.assertEqual(result.returncode, 0, result.stderr)
        objects = [item for item in yaml.safe_load_all(result.stdout) if item]
        for obj in objects:
            for rule in obj.get("rules", []):
                self.assertNotIn("snapshotrecords", rule.get("resources", []))

    def test_enabled_role_is_namespaced_with_five_verbs_only(self):
        result = render({"namespaceOverride": "server-canary", "fullnameOverride": "canary-server",
                         "snapshotMetadata": {"enabled": True, "namespace": "metadata-canary"}})
        self.assertEqual(result.returncode, 0, result.stderr)
        objects = [item for item in yaml.safe_load_all(result.stdout) if item]
        role = next(item for item in objects if item["kind"] == "Role")
        self.assertEqual(role["metadata"]["namespace"], "metadata-canary")
        self.assertEqual(role["rules"], [{"apiGroups": ["sandbox.opensandbox.io"],
                                        "resources": ["snapshotrecords"],
                                        "verbs": ["get", "list", "create", "update", "delete"]}])
        binding = next(item for item in objects if item["kind"] == "RoleBinding")
        self.assertEqual(binding["metadata"]["namespace"], "metadata-canary")
        self.assertEqual(binding["subjects"], [{"kind": "ServiceAccount", "name": "canary-server", "namespace": "server-canary"}])
        self.assertEqual(binding["roleRef"]["kind"], "Role")
        for item in objects:
            if item["kind"] == "ClusterRole":
                for rule in item["rules"]:
                    self.assertNotIn("snapshotrecords", rule.get("resources", []))

    def test_enabled_requires_explicit_metadata_namespace(self):
        result = render({"snapshotMetadata": {"enabled": True}})
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("snapshotMetadata.namespace", result.stderr)

    def test_helm_crd_matches_generated_schema_and_keeps_records(self):
        result = render({}, "opensandbox-controller")
        self.assertEqual(result.returncode, 0, result.stderr)
        objects = [item for item in yaml.safe_load_all(result.stdout) if item]
        crd = next(item for item in objects if item["kind"] == "CustomResourceDefinition"
                   and item["metadata"]["name"] == "snapshotrecords.sandbox.opensandbox.io")
        generated = yaml.safe_load((KUBERNETES / "config/crd/bases/sandbox.opensandbox.io_snapshotrecords.yaml").read_text(encoding="utf-8"))
        self.assertEqual(crd["spec"], generated["spec"])
        self.assertEqual(crd["metadata"]["annotations"]["helm.sh/resource-policy"], "keep")


if __name__ == "__main__":
    unittest.main()
