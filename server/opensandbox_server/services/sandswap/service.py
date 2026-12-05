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

"""SandswapService: the sandswap runtime backend.

An OpenSandbox sandbox maps one-to-one onto a Sandswap SandFS. Creation is a
SandFS record on the gateway (no boot, no image pull, no snapshot restore);
commands run through the external sandswap-adapter; expiry deletes the SandFS.
"""

from __future__ import annotations

import asyncio
import logging
import time
from contextlib import contextmanager
from datetime import datetime, timedelta, timezone
from threading import Lock, RLock, Timer
from typing import Any, Dict, Iterator, Optional

from fastapi import HTTPException
from starlette import status

from opensandbox_server.api.schema import (
    CreateSandboxRequest,
    CreateSandboxResponse,
    Endpoint,
    ImageSpec,
    ListSandboxesRequest,
    ListSandboxesResponse,
    PatchSandboxMetadataRequest,
    RenewSandboxExpirationRequest,
    RenewSandboxExpirationResponse,
    Sandbox,
    SandboxStatus,
)
from opensandbox_server.config import AppConfig, SandswapRuntimeConfig, get_config
from opensandbox_server.services.constants import (
    DEFAULT_EGRESS_POLICY_PORT,
    DEFAULT_EXECD_PORT,
    SandboxErrorCodes,
)
from opensandbox_server.services.diagnostics import DiagnosticContext, DiagnosticResult
from opensandbox_server.services.execd_auth import ExecdTokenManager, build_execd_auth_headers
from opensandbox_server.services.extension_service import ExtensionService
from opensandbox_server.services.helpers import (
    build_list_sandboxes_response,
    parse_timestamp,
)
from opensandbox_server.services.sandswap.client import (
    SandswapApiError,
    SandswapGatewayClient,
    SandswapNotFoundError,
)
from opensandbox_server.services.sandswap.mapping import (
    UnsupportedFieldError,
    map_create_request,
    map_status,
    sandbox_id_from_sandfs_id,
    sandfs_id_from_sandbox_id,
)
from opensandbox_server.services.sandswap.records import SandswapRecordStore
from opensandbox_server.services.sandbox_service import SandboxService
from opensandbox_server.services.validators import (
    calculate_expiration_or_raise,
    ensure_future_expiration,
    ensure_timeout_within_limit,
)

_EXPIRY_RETRY_SECONDS = 30
_TOKEN_MANAGER_UNSET = object()

logger = logging.getLogger(__name__)


def _optional_timestamp(value: Optional[str]) -> Optional[datetime]:
    """Parse an RFC3339 timestamp; an absent one stays None (no expiry / no transition)."""
    if not value:
        return None
    return parse_timestamp(value)


class SandswapService(SandboxService, ExtensionService):
    """sandbox runtime backed by the Sandswap gateway human API."""

    def __init__(
        self,
        config: Optional[AppConfig] = None,
        *,
        client: Optional[SandswapGatewayClient] = None,
        record_store: Optional[SandswapRecordStore] = None,
        token_manager: Any = _TOKEN_MANAGER_UNSET,
    ) -> None:
        self._app_config = config or get_config()
        if self._app_config.sandswap is None:
            raise ValueError("[sandswap] is required to use SandswapService")
        self._cfg: SandswapRuntimeConfig = self._app_config.sandswap
        self._client = client or SandswapGatewayClient.from_config(self._cfg)
        self._records = record_store or SandswapRecordStore()
        if token_manager is _TOKEN_MANAGER_UNSET:
            execd_config = self._app_config.execd
            token_manager = (
                ExecdTokenManager(execd_config)
                if execd_config is not None and execd_config.auth_signing_key_file
                else None
            )
        self._token_manager: Optional[ExecdTokenManager] = token_manager
        self._expiration_lock = Lock()
        self._sandbox_expirations: Dict[str, datetime] = {}
        self._expiration_timers: Dict[str, Timer] = {}
        self._lifecycle_locks_lock = Lock()
        self._lifecycle_locks: Dict[str, RLock] = {}
        self.restore_expirations()

    # -- lifecycle ---------------------------------------------------------

    async def create_sandbox(self, request: CreateSandboxRequest) -> CreateSandboxResponse:
        ensure_timeout_within_limit(
            request.timeout, self._app_config.server.max_sandbox_timeout_seconds
        )
        # Human API calls are synchronous HTTP; keep the event loop responsive.
        return await asyncio.to_thread(self._create_sandbox_sync, request)

    def _create_sandbox_sync(self, request: CreateSandboxRequest) -> CreateSandboxResponse:
        create_started = time.perf_counter()
        try:
            spec = map_create_request(request, self._cfg)
        except UnsupportedFieldError as exc:
            raise self._unsupported_field(exc) from exc
        created_at = datetime.now(timezone.utc)
        expires_at = (
            calculate_expiration_or_raise(created_at, request.timeout)
            if request.timeout is not None
            else None
        )
        body = spec.to_sandfs_request(
            agent_id=self._cfg.agent_id,
            name="opensandbox",
            description=f"opensandbox sandbox (image {spec.image_uri})",
        )
        gateway_started = time.perf_counter()
        try:
            remote = self._client.create_sandfs(body)
        except SandswapApiError as exc:
            raise self._api_error(exc) from exc
        gateway_ms = (time.perf_counter() - gateway_started) * 1000
        sandfs_id = remote.get("sandfs_id")
        if not isinstance(sandfs_id, str) or not sandfs_id:
            raise HTTPException(
                status_code=status.HTTP_502_BAD_GATEWAY,
                detail={
                    "code": SandboxErrorCodes.SANDSWAP_API_ERROR,
                    "message": "Sandswap created the SandFS without returning a sandfs_id.",
                },
            )
        sandbox_id = sandbox_id_from_sandfs_id(sandfs_id)
        self._records.put(
            {
                "sandbox_id": sandbox_id,
                "sandfs_id": sandfs_id,
                "agent_id": self._cfg.agent_id,
                "template": spec.template,
                "mode": spec.mode,
                "image": spec.image_uri,
                "env": spec.env,
                "metadata": spec.metadata,
                "extensions": None,
                "entrypoint": spec.entrypoint,
                "created_at": created_at.isoformat(),
                "expires_at": expires_at.isoformat() if expires_at else None,
            }
        )
        if expires_at is not None:
            self._schedule_expiration(sandbox_id, expires_at)
        logger.info(
            "sandswap create served: sandbox=%s template=%s mode=%s pull=%s total_ms=%.1f gateway_ms=%.1f",
            sandbox_id,
            spec.template,
            spec.mode,
            remote.get("pull_status", ""),
            (time.perf_counter() - create_started) * 1000,
            gateway_ms,
        )
        return CreateSandboxResponse(
            id=sandbox_id,
            status=SandboxStatus(
                state="Running", reason=None, message=None, last_transition_at=None
            ),
            metadata=spec.metadata or None,
            extensions=None,
            platform=None,
            expires_at=expires_at,
            created_at=created_at,
            entrypoint=list(spec.entrypoint),
        )

    def list_sandboxes(self, request: ListSandboxesRequest) -> ListSandboxesResponse:
        try:
            remotes = list(self._client.iter_all_sandfs())
        except SandswapApiError as exc:
            logger.warning(f"Cannot list sandswap sandboxes: {exc}")
            raise HTTPException(
                status_code=status.HTTP_503_SERVICE_UNAVAILABLE,
                detail={
                    "code": SandboxErrorCodes.SANDSWAP_API_UNAVAILABLE,
                    "message": "Cannot read the complete sandbox list.",
                },
            ) from exc
        records = {record["sandbox_id"]: record for record in self._records.list()}
        objects = []
        for remote in remotes:
            sandfs_id = remote.get("sandfs_id")
            if not isinstance(sandfs_id, str) or not sandfs_id:
                continue
            record = records.get(sandbox_id_from_sandfs_id(sandfs_id))
            # A SandFS without a local record was not created through
            # OpenSandbox (the agent may serve other clients); it is not ours.
            if record is not None:
                objects.append(self._to_sandbox(record, remote))
        return build_list_sandboxes_response(objects, request)

    def get_sandbox(self, sandbox_id: str) -> Sandbox:
        sandfs_id = self._sandfs_id_or_400(sandbox_id)
        record = self._records.get(sandbox_id)
        if record is None:
            raise self._not_found(sandbox_id)
        try:
            remote = self._client.get_sandfs(sandfs_id)
        except SandswapNotFoundError:
            # Deleted on the Sandswap side (operator, seed tool): stop tracking it.
            self._forget(sandbox_id)
            raise self._not_found(sandbox_id) from None
        except SandswapApiError as exc:
            raise self._api_error(exc, sandbox_id) from exc
        return self._to_sandbox(record, remote)

    def delete_sandbox(self, sandbox_id: str) -> None:
        sandfs_id = self._sandfs_id_or_400(sandbox_id)
        with self._lifecycle_lock(sandbox_id):
            if self._records.get(sandbox_id) is None:
                raise self._not_found(sandbox_id)
            try:
                self._client.delete_sandfs(sandfs_id)
            except SandswapNotFoundError:
                pass
            except SandswapApiError as exc:
                raise self._api_error(exc, sandbox_id) from exc
            self._forget(sandbox_id)

    def pause_sandbox(self, sandbox_id: str) -> None:
        self._reject_pause_resume(sandbox_id, "pause")

    def resume_sandbox(self, sandbox_id: str) -> None:
        self._reject_pause_resume(sandbox_id, "resume")

    def renew_expiration(
        self,
        sandbox_id: str,
        request: RenewSandboxExpirationRequest,
    ) -> RenewSandboxExpirationResponse:
        self._sandfs_id_or_400(sandbox_id)
        with self._lifecycle_lock(sandbox_id):
            expires_at = ensure_future_expiration(request.expires_at)
            record = self._records.update(sandbox_id, expires_at=expires_at.isoformat())
            if record is None:
                raise self._not_found(sandbox_id)
            self._schedule_expiration(sandbox_id, expires_at)
        return RenewSandboxExpirationResponse(expires_at=expires_at)

    def patch_sandbox_metadata(
        self, sandbox_id: str, patch: PatchSandboxMetadataRequest
    ) -> Sandbox:
        self._sandfs_id_or_400(sandbox_id)
        with self._lifecycle_lock(sandbox_id):
            record = self._records.get(sandbox_id)
            if record is None:
                raise self._not_found(sandbox_id)
            metadata = SandboxService._apply_metadata_patch(record.get("metadata") or {}, dict(patch))
            self._records.update(sandbox_id, metadata=metadata)
        return self.get_sandbox(sandbox_id)

    # -- endpoints ---------------------------------------------------------

    def get_endpoint(
        self,
        sandbox_id: str,
        port: int,
        resolve_internal: bool = False,
        expires: Optional[int] = None,
        use_proxy_host: bool = False,
    ) -> Endpoint:
        self.validate_port(port)
        if expires is not None:
            raise self._unsupported("signed endpoint routes (expires)")
        self._sandfs_id_or_400(sandbox_id)
        if self._records.get(sandbox_id) is None:
            raise self._not_found(sandbox_id)
        base = f"{self._cfg.adapter_endpoint.rstrip('/')}/sandboxes/{sandbox_id}"
        if port == DEFAULT_EGRESS_POLICY_PORT:
            # SDK create flows resolve the policy port unconditionally; the
            # adapter answers 501 so the lookup resolves but nothing pretends
            # a runtime policy exists.
            return Endpoint(endpoint=base)
        if port != DEFAULT_EXECD_PORT:
            raise self._unsupported(
                f"endpoint port {port} (sandswap sandboxes expose no inbound ports)"
            )
        return Endpoint(endpoint=base, headers=self._execd_auth_headers(sandbox_id))

    # -- diagnostics -------------------------------------------------------

    def get_sandbox_diagnostic_context(self, sandbox_id: str) -> DiagnosticContext:
        sandbox = self.get_sandbox(sandbox_id)
        record = self._records.get(sandbox_id) or {}
        return DiagnosticContext(
            sandboxId=sandbox_id,
            state=sandbox.status.state,
            backendType="sandswap",
            backendIdentifiers={
                "sandfsId": record.get("sandfs_id", ""),
                "template": record.get("template", ""),
                "gatewayUrl": self._cfg.gateway_url,
            },
        )

    def get_sandbox_log_diagnostics(self, sandbox_id: str, scope: str) -> DiagnosticResult:
        raise self._unsupported("sandbox log diagnostics", status.HTTP_501_NOT_IMPLEMENTED)

    def get_sandbox_event_diagnostics(self, sandbox_id: str, scope: str) -> DiagnosticResult:
        raise self._unsupported("sandbox event diagnostics", status.HTTP_501_NOT_IMPLEMENTED)

    def get_sandbox_logs(self, sandbox_id: str, tail: int = 100) -> str:
        raise self._unsupported("sandbox logs", status.HTTP_501_NOT_IMPLEMENTED)

    def get_sandbox_events(self, sandbox_id: str, limit: int = 50) -> str:
        raise self._unsupported("sandbox events", status.HTTP_501_NOT_IMPLEMENTED)

    # -- extension reads ---------------------------------------------------

    def get_access_renew_extend_seconds(self, sandbox_id: str) -> Optional[int]:
        return None

    # -- expiration --------------------------------------------------------

    def restore_expirations(self) -> None:
        """Re-arm expiration timers from the persisted records after a restart.

        Records whose SandFS is already gone are dropped by the timer firing
        immediately, so no gateway call is needed here.
        """
        for record in self._records.list():
            expires_at = _optional_timestamp(record.get("expires_at"))
            if expires_at is not None:
                self._schedule_expiration(record["sandbox_id"], expires_at)

    def _schedule_expiration(
        self,
        sandbox_id: str,
        expires_at: datetime,
        *,
        update_expiration: bool = True,
    ) -> None:
        delay = max(0.0, (expires_at - datetime.now(timezone.utc)).total_seconds())
        timer = Timer(delay, self._expire_sandbox, args=(sandbox_id,))
        timer.daemon = True
        with self._expiration_lock:
            # Replace any running timer so renewals take effect immediately.
            existing = self._expiration_timers.pop(sandbox_id, None)
            if existing is not None:
                existing.cancel()
            if update_expiration:
                self._sandbox_expirations[sandbox_id] = expires_at
            self._expiration_timers[sandbox_id] = timer
        timer.start()

    def _expire_sandbox(self, sandbox_id: str) -> None:
        with self._lifecycle_lock(sandbox_id):
            record = self._records.get(sandbox_id)
            if record is None:
                self._remove_expiration_tracking(sandbox_id)
                return
            # A renewal that landed while this callback waited for the lock
            # already re-armed the timer under the same lock; honor it.
            expires_at = _optional_timestamp(record.get("expires_at"))
            if expires_at is not None and expires_at > datetime.now(timezone.utc):
                return
            try:
                self._client.delete_sandfs(record["sandfs_id"])
            except SandswapNotFoundError:
                pass
            except SandswapApiError as exc:
                logger.warning(
                    f"Failed to expire sandswap sandbox {sandbox_id}: {exc} — "
                    f"retrying in {_EXPIRY_RETRY_SECONDS}s"
                )
                self._schedule_expiration(
                    sandbox_id,
                    datetime.now(timezone.utc) + timedelta(seconds=_EXPIRY_RETRY_SECONDS),
                    update_expiration=False,
                )
                return
            self._forget(sandbox_id)
            logger.info(f"sandswap sandbox expired: {sandbox_id}")

    def _remove_expiration_tracking(self, sandbox_id: str) -> None:
        with self._expiration_lock:
            timer = self._expiration_timers.pop(sandbox_id, None)
            if timer is not None:
                timer.cancel()
            self._sandbox_expirations.pop(sandbox_id, None)

    def _forget(self, sandbox_id: str) -> None:
        self._records.delete(sandbox_id)
        self._remove_expiration_tracking(sandbox_id)

    def close(self) -> None:
        with self._expiration_lock:
            timers = list(self._expiration_timers.values())
            self._expiration_timers.clear()
            self._sandbox_expirations.clear()
        for timer in timers:
            timer.cancel()
        self._client.close()

    # -- helpers -----------------------------------------------------------

    @contextmanager
    def _lifecycle_lock(self, sandbox_id: str) -> Iterator[None]:
        with self._lifecycle_locks_lock:
            lock = self._lifecycle_locks.setdefault(sandbox_id, RLock())
        with lock:
            yield

    def _reject_pause_resume(self, sandbox_id: str, action: str) -> None:
        sandfs_id = self._sandfs_id_or_400(sandbox_id)
        if self._records.get(sandbox_id) is None:
            try:
                self._client.get_sandfs(sandfs_id)
            except SandswapNotFoundError as exc:
                raise self._not_found(sandbox_id) from exc
            except SandswapApiError as exc:
                raise self._api_error(exc, sandbox_id) from exc
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.PAUSE_RESUME_NOT_SUPPORTED,
                "message": (
                    f"{action} is not supported on the sandswap runtime: Sandswap has no "
                    "pause/resume. Compute is released automatically when a sandbox goes idle "
                    "and its SandFS stays persistent; delete the sandbox to release storage."
                ),
            },
        )

    def _sandfs_id_or_400(self, sandbox_id: str) -> str:
        try:
            return sandfs_id_from_sandbox_id(sandbox_id)
        except ValueError as exc:
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": str(exc),
                },
            ) from exc

    def _execd_auth_headers(self, sandbox_id: str) -> Optional[dict[str, str]]:
        if self._token_manager is None:
            return None
        # The adapter derives the same raw token from the shared key ring with
        # the sandbox id as nonce, so no verifier has to travel anywhere.
        raw_token = self._token_manager.resolve_raw_token(
            self._token_manager.mint_env_value(nonce=sandbox_id)
        )
        return build_execd_auth_headers(raw_token)

    def _to_sandbox(self, record: dict, remote: dict) -> Sandbox:
        state, reason, message = map_status(remote.get("status", ""))
        return Sandbox(
            id=record["sandbox_id"],
            image=ImageSpec(uri=record.get("image", ""), auth=None),
            snapshot_id=None,
            platform=None,
            allocation=None,
            entrypoint=record.get("entrypoint") or None,
            metadata=record.get("metadata") or None,
            extensions=record.get("extensions") or None,
            created_at=_optional_timestamp(record.get("created_at")) or datetime.now(timezone.utc),
            expires_at=_optional_timestamp(record.get("expires_at")),
            status=SandboxStatus(
                state=state,
                reason=reason,
                message=message,
                last_transition_at=_optional_timestamp(remote.get("created_at")),
            ),
        )

    def _not_found(self, sandbox_id: str) -> HTTPException:
        return HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail={
                "code": SandboxErrorCodes.SANDSWAP_SANDBOX_NOT_FOUND,
                "message": f"Sandbox {sandbox_id} not found.",
            },
        )

    def _unsupported_field(self, exc: UnsupportedFieldError) -> HTTPException:
        return HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_PARAMETER,
                "message": f"{exc.field} is not supported on sandswap: {exc.reason}",
            },
        )

    def _api_error(
        self, exc: SandswapApiError, sandbox_id: Optional[str] = None
    ) -> HTTPException:
        if isinstance(exc, SandswapNotFoundError):
            return self._not_found(sandbox_id or "unknown")
        if exc.status_code == 422 and exc.error_code == "TEMPLATE_NOT_FOUND":
            return HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.SANDSWAP_TEMPLATE_NOT_FOUND,
                    "message": exc.message,
                },
            )
        if exc.status_code == 503:
            return HTTPException(
                status_code=status.HTTP_503_SERVICE_UNAVAILABLE,
                detail={
                    "code": SandboxErrorCodes.SANDSWAP_API_UNAVAILABLE,
                    "message": exc.message,
                },
            )
        if exc.status_code == 409:
            return HTTPException(
                status_code=status.HTTP_409_CONFLICT,
                detail={
                    "code": SandboxErrorCodes.SANDSWAP_API_ERROR,
                    "message": exc.message,
                },
            )
        logger.warning(f"Sandswap gateway error (sandbox={sandbox_id}): {exc.status_code} {exc.message}")
        return HTTPException(
            status_code=status.HTTP_502_BAD_GATEWAY,
            detail={
                "code": SandboxErrorCodes.SANDSWAP_API_ERROR,
                "message": exc.message,
            },
        )

    @staticmethod
    def _unsupported(
        feature: str, status_code: int = status.HTTP_400_BAD_REQUEST
    ) -> HTTPException:
        return HTTPException(
            status_code=status_code,
            detail={
                "code": SandboxErrorCodes.SANDSWAP_UNSUPPORTED,
                "message": f"{feature} is not supported on sandswap.",
            },
        )
