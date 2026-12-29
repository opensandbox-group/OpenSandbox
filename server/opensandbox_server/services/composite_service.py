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

import inspect
import logging
from typing import Optional

from fastapi import HTTPException
from fastapi.concurrency import run_in_threadpool

from opensandbox_server.api.schema import (
    CreateSandboxRequest,
    CreateSandboxResponse,
    Endpoint,
    ListSandboxesRequest,
    ListSandboxesResponse,
    NetworkRule,
    PatchSandboxMetadataRequest,
    RenewSandboxExpirationRequest,
    RenewSandboxExpirationResponse,
    Sandbox,
)
from opensandbox_server.services.diagnostics import DiagnosticContext, DiagnosticResult
from opensandbox_server.services.extension_service import ExtensionService
from opensandbox_server.services.fast_sandbox.service import FastSandboxService
from opensandbox_server.services.k8s.kubernetes_service import KubernetesSandboxService
from opensandbox_server.services.helpers import build_list_sandboxes_response
from opensandbox_server.services.sandbox_service import SandboxService

logger = logging.getLogger(__name__)


class CompositeSandboxService(SandboxService, ExtensionService):
    def __init__(self, kubernetes: KubernetesSandboxService, fsb: FastSandboxService):
        self._kubernetes = kubernetes
        self._fsb = fsb

    @property
    def fsb_service(self) -> FastSandboxService:
        """The fsb backend, for background integrations."""
        return self._fsb

    def _backend(self, sandbox_id: str) -> KubernetesSandboxService | FastSandboxService:
        return self._fsb if sandbox_id.startswith("fsb-") else self._kubernetes

    def set_tenant_provider(self, provider: object) -> None:
        self._kubernetes.set_tenant_provider(provider)
        self._fsb.set_tenant_provider(provider)

    def set_jwks_invalidator(self, invalidator: Optional[object]) -> None:
        self._kubernetes.set_jwks_invalidator(invalidator)

    def get_egress_signing_jwk(
        self, scope: str, sandbox_id: str, kid: str
    ) -> Optional[dict]:
        return self._kubernetes.get_egress_signing_jwk(scope, sandbox_id, kid)

    def close(self) -> None:
        self._fsb.close()
        self._kubernetes.close()

    async def aclose(self) -> None:
        try:
            fsb_aclose = getattr(self._fsb, "aclose", None)
            if inspect.iscoroutinefunction(fsb_aclose):
                await fsb_aclose()
            else:
                self._fsb.close()
        finally:
            self._kubernetes.close()

    async def create_sandbox(self, request: CreateSandboxRequest) -> CreateSandboxResponse:
        # templateId is the unambiguous fsb selector: fsb sandboxes are
        # the microVM catalog and coexist with the container-sandbox
        # workload provider. A snapshotId resolved to an fsb-produced
        # artifact (restore_config.backend == "fsb") selects fsb the same
        # way; every other create stays with it.
        if (request.template_id or "").strip():
            return await self._fsb.create_sandbox(request)
        if (request.snapshot_id or "").strip() and request.resolved_snapshot_backend == "fsb":
            return await self._fsb.create_sandbox(request)
        return await self._kubernetes.create_sandbox(request)

    def list_sandboxes(self, request: ListSandboxesRequest) -> ListSandboxesResponse:
        try:
            metadata = request.filter.metadata if request.filter else None
            objects = self._kubernetes.list_sandbox_objects(metadata=metadata) + self._fsb.list_sandbox_objects()
            objects.sort(key=lambda sandbox: sandbox.id)
            return build_list_sandboxes_response(objects, request)
        except HTTPException:
            raise
        except Exception as exc:
            logger.warning(f"Cannot read complete sandbox list: {exc}")
            raise HTTPException(
                503,
                detail={
                    "code": "SANDBOX_LIST_UNAVAILABLE",
                    "message": "Cannot read the complete sandbox list.",
                },
            ) from exc

    def get_sandbox(self, sandbox_id: str) -> Sandbox:
        return self._backend(sandbox_id).get_sandbox(sandbox_id)

    def patch_sandbox_metadata(
        self, sandbox_id: str, patch: PatchSandboxMetadataRequest
    ) -> Sandbox:
        return self._backend(sandbox_id).patch_sandbox_metadata(sandbox_id, patch)

    def delete_sandbox(self, sandbox_id: str) -> None:
        self._backend(sandbox_id).delete_sandbox(sandbox_id)

    def pause_sandbox(self, sandbox_id: str) -> None:
        self._backend(sandbox_id).pause_sandbox(sandbox_id)

    def resume_sandbox(self, sandbox_id: str) -> None:
        self._backend(sandbox_id).resume_sandbox(sandbox_id)

    def resume_sandbox_with_timeout(self, sandbox_id: str, timeout: int) -> None:
        self._backend(sandbox_id).resume_sandbox_with_timeout(sandbox_id, timeout)

    def renew_expiration(
        self, sandbox_id: str, request: RenewSandboxExpirationRequest, *, extend_only: bool = False
    ) -> RenewSandboxExpirationResponse:
        return self._backend(sandbox_id).renew_expiration(
            sandbox_id, request, extend_only=extend_only
        )

    def get_endpoint(
        self,
        sandbox_id: str,
        port: int,
        resolve_internal: bool = False,
        expires: int | None = None,
        use_proxy_host: bool = False,
    ) -> Endpoint:
        return self._backend(sandbox_id).get_endpoint(
            sandbox_id, port, resolve_internal, expires, use_proxy_host
        )

    def get_access_renew_extend_seconds(self, sandbox_id: str) -> int | None:
        return self._backend(sandbox_id).get_access_renew_extend_seconds(sandbox_id)

    def uses_control_plane_egress_routing(self, sandbox_id: str) -> bool:
        return self._backend(sandbox_id).uses_control_plane_egress_routing(sandbox_id)

    def get_network_policy(self, sandbox_id: str) -> dict:
        return self._backend(sandbox_id).get_network_policy(sandbox_id)

    def patch_network_policy(self, sandbox_id: str, rules: list[NetworkRule]) -> dict:
        return self._backend(sandbox_id).patch_network_policy(sandbox_id, rules)

    def delete_network_policy_rules(self, sandbox_id: str, targets: list[str]) -> dict:
        return self._backend(sandbox_id).delete_network_policy_rules(sandbox_id, targets)

    # -- credential vault (fsb relay only, OSEP-0022) -----------------------

    def create_credential_vault(self, sandbox_id: str, request) -> dict:
        return self._fsb.create_credential_vault(sandbox_id, request)

    def get_credential_vault(self, sandbox_id: str) -> dict:
        return self._fsb.get_credential_vault(sandbox_id)

    def patch_credential_vault(self, sandbox_id: str, request) -> dict:
        return self._fsb.patch_credential_vault(sandbox_id, request)

    def delete_credential_vault(self, sandbox_id: str) -> None:
        self._fsb.delete_credential_vault(sandbox_id)

    def list_credential_vault_credentials(self, sandbox_id: str) -> dict:
        return self._fsb.list_credential_vault_credentials(sandbox_id)

    def get_credential_vault_credential(self, sandbox_id: str, name: str) -> dict:
        return self._fsb.get_credential_vault_credential(sandbox_id, name)

    def list_credential_vault_bindings(self, sandbox_id: str) -> dict:
        return self._fsb.list_credential_vault_bindings(sandbox_id)

    def get_credential_vault_binding(self, sandbox_id: str, name: str) -> dict:
        return self._fsb.get_credential_vault_binding(sandbox_id, name)

    def get_sandbox_log_diagnostics(self, sandbox_id: str, scope: str) -> DiagnosticResult:
        return self._backend(sandbox_id).get_sandbox_log_diagnostics(sandbox_id, scope)

    def get_sandbox_diagnostic_context(self, sandbox_id: str) -> DiagnosticContext:
        return self._backend(sandbox_id).get_sandbox_diagnostic_context(sandbox_id)

    def get_sandbox_event_diagnostics(self, sandbox_id: str, scope: str) -> DiagnosticResult:
        return self._backend(sandbox_id).get_sandbox_event_diagnostics(sandbox_id, scope)

    def get_sandbox_logs(
        self,
        sandbox_id: str,
        tail: int = 100,
    ) -> str:
        return self._backend(sandbox_id).get_sandbox_logs(sandbox_id, tail)

    def get_sandbox_events(self, sandbox_id: str, limit: int = 50) -> str:
        return self._backend(sandbox_id).get_sandbox_events(sandbox_id, limit)


async def resolve_public_endpoint(
    service: SandboxService, sandbox_id: str, port: int, expires: int | None
) -> Endpoint:
    """Only Fast Sandbox can build its public route entirely from in-memory state."""
    backend = service._backend(sandbox_id) if isinstance(service, CompositeSandboxService) else service
    if isinstance(backend, FastSandboxService):
        endpoint = backend.get_cached_endpoint(sandbox_id, port, expires)
        if endpoint is not None:
            return endpoint
    # Docker and Kubernetes may perform blocking I/O, and so does Fast Sandbox when the
    # Sandbox CR for the execd token isn't cached. Keep the shared AnyIO limiter.
    return await run_in_threadpool(backend.get_endpoint, sandbox_id, port, expires=expires)
