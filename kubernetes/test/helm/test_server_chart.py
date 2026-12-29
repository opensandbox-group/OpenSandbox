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

# Copyright 2026 Alibaba Group Holding Ltd.
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy at http://www.apache.org/licenses/LICENSE-2.0

"""Render the real chart to verify single-writer rollout configuration."""

import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path

import yaml


KUBERNETES = Path(__file__).resolve().parents[2]
CHART = KUBERNETES / "charts" / "opensandbox-server"


def render_deployment(server_values):
    helm = shutil.which("helm")
    if helm is None:
        raise RuntimeError("Helm must be installed to run chart rendering tests")
    with tempfile.TemporaryDirectory() as directory:
        values = Path(directory) / "values.yaml"
        values.write_text(yaml.safe_dump({"server": server_values}), encoding="utf-8")
        result = subprocess.run(
            [helm, "template", "metadata-test", str(CHART), "-f", str(values)],
            check=True,
            capture_output=True,
            text=True,
        )
    return next(
        obj
        for obj in yaml.safe_load_all(result.stdout)
        if obj
        and obj["kind"] == "Deployment"
        and obj["metadata"]["name"] == "opensandbox-server"
    )


class ServerChartTests(unittest.TestCase):
    def test_default_preserves_replica_count_and_kubernetes_rollout_default(self):
        deployment = render_deployment({})
        self.assertEqual(deployment["spec"]["replicas"], 2)
        self.assertNotIn("strategy", deployment["spec"])

    def test_single_writer_renders_recreate_and_existing_database_claim(self):
        example = (
            KUBERNETES / "config/samples/opensandbox-server-single-writer.values.yaml"
        )
        deployment = render_deployment(yaml.safe_load(example.read_text())["server"])
        self.assertEqual(deployment["spec"]["replicas"], 1)
        self.assertEqual(deployment["spec"].get("strategy"), {"type": "Recreate"})
        pod_spec = deployment["spec"]["template"]["spec"]
        self.assertIn(
            {
                "name": "metadata",
                "persistentVolumeClaim": {
                    "claimName": "opensandbox-metadata",
                },
            },
            pod_spec["volumes"],
        )
        self.assertIn(
            {"name": "metadata", "mountPath": "/root/.opensandbox"},
            pod_spec["containers"][0]["volumeMounts"],
        )

    def test_explicit_rolling_update_preserves_zero_surge(self):
        deployment = render_deployment(
            {
                "strategy": {
                    "type": "RollingUpdate",
                    "rollingUpdate": {
                        "maxSurge": 0,
                        "maxUnavailable": 1,
                    },
                },
            }
        )
        self.assertEqual(
            deployment["spec"].get("strategy"),
            {
                "type": "RollingUpdate",
                "rollingUpdate": {
                    "maxSurge": 0,
                    "maxUnavailable": 1,
                },
            },
        )


if __name__ == "__main__":
    unittest.main()
