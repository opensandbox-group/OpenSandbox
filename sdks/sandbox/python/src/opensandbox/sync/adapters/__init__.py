#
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
#
"""
Synchronous adapter implementations.
"""

from opensandbox.sync.adapters.command_adapter import CommandsAdapterSync
from opensandbox.sync.adapters.egress_adapter import EgressAdapterSync
from opensandbox.sync.adapters.factory import AdapterFactorySync
from opensandbox.sync.adapters.filesystem_adapter import FilesystemAdapterSync
from opensandbox.sync.adapters.health_adapter import HealthAdapterSync
from opensandbox.sync.adapters.isolated_adapter import IsolatedSessionsAdapterSync
from opensandbox.sync.adapters.isolated_filesystem_adapter import (
    IsolatedFilesystemAdapterSync,
)
from opensandbox.sync.adapters.metrics_adapter import MetricsAdapterSync
from opensandbox.sync.adapters.network_policy_adapter import NetworkPolicyAdapterSync
from opensandbox.sync.adapters.sandboxes_adapter import SandboxesAdapterSync

__all__ = [
    "CommandsAdapterSync",
    "EgressAdapterSync",
    "FilesystemAdapterSync",
    "HealthAdapterSync",
    "IsolatedFilesystemAdapterSync",
    "IsolatedSessionsAdapterSync",
    "MetricsAdapterSync",
    "NetworkPolicyAdapterSync",
    "SandboxesAdapterSync",
    "AdapterFactorySync",
]
