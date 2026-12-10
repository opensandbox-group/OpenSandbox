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

"""Render the server chart and verify the container port wiring.

Run from the repository root:

    python3 -m unittest discover -s manifests/charts/server/tests -p 'test_*.py' -v
"""

from pathlib import Path
import re
import subprocess
import tempfile
import textwrap
import unittest


REPO_ROOT = Path(__file__).resolve().parents[4]
CHART = REPO_ROOT / "manifests" / "charts" / "server"


class ServerChartPortTest(unittest.TestCase):
    def render(self, values):
        self.temp = tempfile.TemporaryDirectory(prefix="server-chart-port-")
        self.addCleanup(self.temp.cleanup)
        values_file = Path(self.temp.name) / "values.yaml"
        values_file.write_text(textwrap.dedent(values))
        return subprocess.run(
            ["helm", "template", "opensandbox-server", str(CHART), "-f", str(values_file)],
            text=True,
            capture_output=True,
        )

    def workload(self, result):
        self.assertEqual(result.returncode, 0, result.stderr)
        documents = result.stdout.split("\n---\n")
        deployment = next(doc for doc in documents if re.search(r"^kind: Deployment$", doc, re.MULTILINE))
        service = next(doc for doc in documents if re.search(r"^kind: Service$", doc, re.MULTILINE))
        port = re.search(
            r"^\s*- name: http\s*\n\s+containerPort: (\d+)\s*$",
            deployment,
            re.MULTILINE,
        )
        self.assertIsNotNone(port, deployment)
        return deployment, service, int(port.group(1))

    def assert_named_http_port(self, deployment, service):
        self.assertRegex(service, r"(?m)^\s+- port: 80\s*$")
        self.assertRegex(service, r"(?m)^\s+targetPort: http\s*$")
        self.assertEqual(len(re.findall(r"^\s+port: http\s*$", deployment, re.MULTILINE)), 2)

    def test_default_port_renders_80(self):
        result = self.render("""
            server: {}
        """)
        deployment, service, port = self.workload(result)
        self.assertEqual(port, 80)
        self.assert_named_http_port(deployment, service)

    def test_custom_port_drives_container_and_service(self):
        result = self.render("""
            server:
              port: 8080
            configToml: |
              [server]
              host = "0.0.0.0"
              port = 8080
              api_key = ""
        """)
        deployment, service, port = self.workload(result)
        self.assertEqual(port, 8080)
        self.assert_named_http_port(deployment, service)

    def test_custom_port_without_matching_config_fails(self):
        result = self.render("""
            server:
              port: 8080
            configToml: |
              [server]
              host = "0.0.0.0"
              port = 80
              api_key = ""
        """)
        self.assertNotEqual(result.returncode, 0, result.stdout)
        self.assertIn("server.port (8080)", result.stderr)
        self.assertIn("[server].port (80)", result.stderr)


if __name__ == "__main__":
    unittest.main()
