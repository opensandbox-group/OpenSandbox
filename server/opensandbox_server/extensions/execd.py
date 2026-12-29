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

"""Admission for the dedicated preinstalled-execd VM source mode."""

from fastapi import HTTPException

from opensandbox_server.api.schema import CreateSandboxRequest
from opensandbox_server.config import AppConfig
from opensandbox_server.extensions.keys import BOOTSTRAP_EXECD_ISOLATION_KEY
from opensandbox_server.extensions.validation import get_execd_bootstrap_mode
from opensandbox_server.services.constants import SandboxErrorCodes


def ensure_preinstalled_execd_supported(
    request: CreateSandboxRequest, config: AppConfig, *, provider_supports_preinstalled: bool = False,
) -> None:
    """Reject unsupported requests before any PVC, secret or workload writes."""
    if get_execd_bootstrap_mode(request.extensions) != "preinstalled":
        return
    secure = config.secure_runtime
    if (
        config.runtime.type != "kubernetes" or not provider_supports_preinstalled
        or secure is None or secure.type != "firecracker" or not secure.k8s_runtime_class
    ):
        raise HTTPException(status_code=400, detail={
            "code": SandboxErrorCodes.INVALID_PARAMETER,
            "message": "preinstalled execd requires the Kubernetes BatchSandbox Firecracker runtime.",
        })
    extensions = request.extensions or {}
    if (
        request.image is None or request.snapshot_id or extensions.get("poolRef")
        or request.volumes or request.network_policy is not None
        or (request.credential_proxy and request.credential_proxy.enabled)
        or extensions.get(BOOTSTRAP_EXECD_ISOLATION_KEY) == "enable"
        or (request.platform and request.platform.os != "linux")
        or any(name not in ("cpu", "memory", "ephemeral-storage") for name in (
            request.resource_limits.root if request.resource_limits else {}
        ))
    ):
        raise HTTPException(status_code=400, detail={
            "code": SandboxErrorCodes.INVALID_PARAMETER,
            "message": "preinstalled execd requires an image-based standalone Linux VM source without "
            "pool, restore, volumes, sidecar policy, credential proxy, isolation or device resources.",
        })
