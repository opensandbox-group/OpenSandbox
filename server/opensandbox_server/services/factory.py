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
Factory for creating sandbox service instances from application
configuration (opensandbox_server.config).
"""

import logging
from typing import Optional

from opensandbox_server.config import AppConfig, get_config
from opensandbox_server.services.async_adapter import AsyncSandboxServiceAdapter
from opensandbox_server.services.docker import DockerSandboxService
from opensandbox_server.services.flux import FluxSandboxService
from opensandbox_server.services.k8s import KubernetesSandboxService
from opensandbox_server.services.fast_sandbox import FastSandboxService
from opensandbox_server.services.sandbox_service import SandboxService
from opensandbox_server.services.composite_service import CompositeSandboxService

logger = logging.getLogger(__name__)


def create_sandbox_service(
    service_type: Optional[str] = None,
    config: Optional[AppConfig] = None,
) -> SandboxService:
    """Create the configured sandbox service implementation.

    ``service_type`` overrides ``config.runtime.type``; ``config`` defaults
    to the global config. Raises ValueError for unsupported types.
    """
    active_config = config or get_config()
    selected_type = (service_type or active_config.runtime.type).lower()

    logger.info(f"Creating sandbox service with type: {selected_type}")

    implementations = {
        "docker": DockerSandboxService,
        "kubernetes": KubernetesSandboxService,
        "flux": FluxSandboxService,
        # Future implementations can be added here:
        # "containerd": ContainerdSandboxService,
    }

    if selected_type not in implementations:
        supported_types = ", ".join(implementations.keys())
        raise ValueError(
            f"Unsupported sandbox service type: {selected_type}. "
            f"Supported types: {supported_types}"
        )

    implementation_class = implementations[selected_type]
    service = implementation_class(config=active_config)

    # Flux implements the awaited lifecycle surface natively (grpc.aio).
    # Docker/K8s are still synchronous; wrap them so the async API layer
    # (lifecycle/proxy/renew_intent) can uniformly `await` the service.
    if selected_type in ("docker", "kubernetes"):
        service = AsyncSandboxServiceAdapter(service)
        logger.info("Wrapped %s service in AsyncSandboxServiceAdapter", selected_type)

    return service
