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

"""Run: python3 -m unittest discover -s scripts/tests -p 'test_deployment_pod_pids_docs.py'."""

from __future__ import annotations

from pathlib import Path
import re
import unittest


REPO_ROOT = Path(__file__).resolve().parents[2]


def _fenced_code_blocks(text: str) -> list[str]:
    return re.findall(r"```[^\n]*\n(.*?)```", text, re.DOTALL)


class DeploymentPodPidsDocsTest(unittest.TestCase):
    def _assert_pid_limit_guidance(self, rel_path: str, extra_tokens: tuple[str, ...] = ()) -> None:
        text = (REPO_ROOT / rel_path).read_text(encoding="utf-8")
        for token in (
            "podPidsLimit",
            "65536",
            "-1",
            "16384",
            "pids.max",
            "maxSandboxesPerPod",
            "500–1,000",
            *extra_tokens,
        ):
            with self.subTest(path=rel_path, token=token):
                self.assertTrue(token in text, f"missing {token!r} in {rel_path}")

        blocks = _fenced_code_blocks(text)
        self.assertTrue(
            any(
                "podPidsLimit" in block
                and "/sys/fs/cgroup" in block
                and "kubepods.slice" in block
                and "pids.max" in block
                for block in blocks
            ),
            f"{rel_path} must include a verification snippet that inspects kubelet podPidsLimit and the parent Pod slice pids.max",
        )

    def test_ack_deployment_documents_kubelet_pod_pids_limit(self):
        self._assert_pid_limit_guidance(
            "docs/deployment/ack.md",
            ("/var/lib/kubelet/ack-managed-config.yaml", "cgroup: fork rejected by pids controller"),
        )

    def test_kubernetes_deployment_documents_kubelet_pod_pids_limit(self):
        self._assert_pid_limit_guidance("docs/deployment/index.md")

    def test_benchmark_readme_documents_kubelet_pod_pids_limit(self):
        self._assert_pid_limit_guidance(
            "benchmark/README.md",
            ("ublks_max=65535", "cgroup: fork rejected by pids controller"),
        )


if __name__ == "__main__":
    unittest.main()
