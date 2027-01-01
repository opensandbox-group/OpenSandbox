# Copyright 2025 The OpenSandbox Authors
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

"""
Agent-sandbox template loader and merger.
"""

from typing import Any, Dict, Optional

from opensandbox_server.services.k8s.template_manager import BaseSandboxTemplateManager


class AgentSandboxTemplateManager(BaseSandboxTemplateManager):
    """
    Manager for agent-sandbox Sandbox CR templates.
    """

    def __init__(self, template_file_path: Optional[str] = None):
        super().__init__(template_file_path, template_kind="Agent-sandbox")

    def get_readiness_probe(self) -> Optional[Dict[str, Any]]:
        """Keep the sandbox probe when the runtime replaces the template container list."""
        spec = self.get_base_template().get("spec") or {}
        pod_template = spec.get("podTemplate") or {}
        pod_spec = pod_template.get("spec") or {}
        for container in pod_spec.get("containers") or []:
            if not isinstance(container, dict) or container.get("name") != "sandbox":
                continue
            probe = container.get("readinessProbe")
            if not isinstance(probe, dict):
                return None

            # The generated container omits template ports. Resolve names on this
            # container only, without importing unrelated ports or sidecars.
            action = probe.get("httpGet") or probe.get("tcpSocket")
            if not isinstance(action, dict) or not isinstance(action.get("port"), str):
                return probe
            for port in container.get("ports") or []:
                if not isinstance(port, dict) or port.get("name") != action["port"]:
                    continue
                number = port.get("containerPort")
                if isinstance(number, int):
                    action["port"] = number
                    break
            return probe
        return None
