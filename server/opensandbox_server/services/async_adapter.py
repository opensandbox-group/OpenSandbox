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

# Copyright 2025 Alibaba Group Holding Ltd.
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
Async adapter over a synchronous sandbox service.

The async API layer (lifecycle.py / proxy.py / renew_intent) awaits the
sandbox service for every request. ``FluxSandboxService`` implements those
methods as native coroutines (grpc.aio); ``DockerSandboxService`` and
``KubernetesSandboxService`` are still synchronous. This adapter wraps the
sync implementations so callers can uniformly ``await`` regardless of the
runtime: each call is dispatched to a worker thread via ``asyncio.to_thread``
and therefore never blocks the event loop.

The adapter also forwards ``ExtensionService`` (renew-intent reads workload
extension metadata) so ``require_extension_service`` keeps working for
Docker/K8s.

TODO(remove): drop this adapter once the Docker/K8s services are converted
to native async; callers should then receive the raw service instances.
"""

from __future__ import annotations

import asyncio
import logging
from typing import TYPE_CHECKING, Optional

from opensandbox_server.services.extension_service import ExtensionService
from opensandbox_server.services.sandbox_service import SandboxService

if TYPE_CHECKING:
    from opensandbox_server.api.schema import (
        CreateSandboxRequest,
        CreateSandboxResponse,
        ListSandboxesRequest,
        ListSandboxesResponse,
        PatchSandboxMetadataRequest,
        RenewSandboxExpirationRequest,
        RenewSandboxExpirationResponse,
    )
    from opensandbox_server.models import Endpoint, Sandbox

logger = logging.getLogger(__name__)


class AsyncSandboxServiceAdapter(SandboxService, ExtensionService):
    """Expose a sync ``SandboxService`` implementation through async methods.

    Every wrapped method has the same signature as the underlying sync
    method (``create_sandbox`` is async on all implementations already and
    is awaited directly, no thread hop).
    """

    def __init__(self, inner: SandboxService) -> None:
        self._inner = inner
        # Sanity check at construction: the wrapped service must be a sync
        # implementation. create_sandbox is async on every implementation;
        # probe the lifecycle surface that this adapter actually wraps.
        # Wrapping an already-async service would add a needless thread hop
        # and hide a factory misconfiguration. Partial stubs (tests) that
        # don't define get_sandbox skip the probe.
        import inspect

        probe = getattr(inner, "get_sandbox", None)
        if probe is not None and inspect.iscoroutinefunction(probe):
            raise TypeError(
                f"{type(inner).__name__} appears to be async already; "
                "AsyncSandboxServiceAdapter is for sync implementations only"
            )

    # ------------------------------------------------------------------
    # Identity / passthrough
    # ------------------------------------------------------------------
    def __getattr__(self, name: str):
        # Non-lifecycle attributes (runtime config, docker client, provider
        # handles, ...) resolve against the wrapped service. Method calls on
        # them stay sync — callers reaching for those fields are sync code
        # paths (snapshot service, diagnostics) that already handle sync.
        return getattr(self._inner, name)

    @property
    def inner(self) -> SandboxService:
        """The wrapped synchronous service (for sync code paths)."""
        return self._inner

    # ------------------------------------------------------------------
    # Lifecycle surface awaited by the API layer. create_sandbox is async
    # on every implementation; the rest hop to a worker thread.
    # ------------------------------------------------------------------
    async def create_sandbox(self, request: "CreateSandboxRequest") -> "CreateSandboxResponse":
        return await self._inner.create_sandbox(request)

    async def list_sandboxes(self, request: "ListSandboxesRequest") -> "ListSandboxesResponse":
        return await asyncio.to_thread(self._inner.list_sandboxes, request)

    async def get_sandbox(self, sandbox_id: str) -> "Sandbox":
        return await asyncio.to_thread(self._inner.get_sandbox, sandbox_id)

    async def patch_sandbox_metadata(
        self, sandbox_id: str, patch: "PatchSandboxMetadataRequest"
    ) -> "Sandbox":
        return await asyncio.to_thread(self._inner.patch_sandbox_metadata, sandbox_id, patch)

    async def delete_sandbox(self, sandbox_id: str) -> None:
        await asyncio.to_thread(self._inner.delete_sandbox, sandbox_id)

    async def pause_sandbox(self, sandbox_id: str) -> None:
        await asyncio.to_thread(self._inner.pause_sandbox, sandbox_id)

    async def resume_sandbox(self, sandbox_id: str) -> None:
        await asyncio.to_thread(self._inner.resume_sandbox, sandbox_id)

    async def renew_expiration(
        self,
        sandbox_id: str,
        request: "RenewSandboxExpirationRequest",
    ) -> "RenewSandboxExpirationResponse":
        return await asyncio.to_thread(self._inner.renew_expiration, sandbox_id, request)

    async def get_endpoint(
        self,
        sandbox_id: str,
        port: int,
        resolve_internal: bool = False,
        expires: Optional[int] = None,
    ) -> "Endpoint":
        # Keyword pass-through with signature narrowing: call sites use
        # different subsets (proxy passes resolve_internal, lifecycle passes
        # expires); sync implementations and test stubs may declare fewer
        # optional parameters than the full signature, so only forward what
        # the wrapped callable accepts.
        import inspect

        params = inspect.signature(self._inner.get_endpoint).parameters
        kwargs = {
            "sandbox_id": sandbox_id,
            "port": port,
            "resolve_internal": resolve_internal,
            "expires": expires,
        }
        accepted = {
            k: v
            for k, v in kwargs.items()
            if k in params or any(p.kind == inspect.Parameter.VAR_KEYWORD for p in params.values())
        }
        return await asyncio.to_thread(self._inner.get_endpoint, **accepted)

    # ------------------------------------------------------------------
    # DevOps surface. These are called from sync `def` endpoints (devops.py)
    # which FastAPI already runs on the thread pool; synchronous passthrough
    # keeps that behavior and satisfies the ABC contract.
    # ------------------------------------------------------------------
    def get_sandbox_logs(self, sandbox_id: str, tail: int = 100, since: str | None = None) -> str:
        return self._inner.get_sandbox_logs(sandbox_id, tail=tail, since=since)

    def get_sandbox_inspect(self, sandbox_id: str) -> str:
        return self._inner.get_sandbox_inspect(sandbox_id)

    def get_sandbox_events(self, sandbox_id: str, limit: int = 50) -> str:
        return self._inner.get_sandbox_events(sandbox_id, limit=limit)

    # ------------------------------------------------------------------
    # ExtensionService surface (renew-intent). Docker/K8s implement this
    # synchronously; flux natively async and is never wrapped.
    # ------------------------------------------------------------------
    async def get_access_renew_extend_seconds(self, sandbox_id: str) -> Optional[int]:
        return await asyncio.to_thread(
            self._inner.get_access_renew_extend_seconds, sandbox_id
        )
