#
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
#
"""Diagnostics service adapter implementation."""

import logging

import httpx  # type: ignore[reportMissingImports]

from opensandbox._httpx import (
    build_async_redirect_client_options,
    non_closing_async_transport,
)
from opensandbox.adapters.converter.diagnostic_model_converter import (
    DiagnosticModelConverter,
)
from opensandbox.adapters.converter.exception_converter import ExceptionConverter
from opensandbox.adapters.converter.response_handler import (
    handle_api_error,
    require_parsed,
)
from opensandbox.config import ConnectionConfig
from opensandbox.internal.lifecycle_headers import (
    apply_default_lifecycle_api_key,
    resolve_lifecycle_api_key,
)
from opensandbox.models.diagnostics import DiagnosticContent, DiagnosticContext
from opensandbox.services.diagnostics import Diagnostics

logger = logging.getLogger(__name__)


class DiagnosticsAdapter(Diagnostics):
    """Adapter for sandbox diagnostics management API operations."""

    def __init__(self, connection_config: ConnectionConfig) -> None:
        self.connection_config = connection_config
        from opensandbox.api.diagnostic import AuthenticatedClient

        api_key = self.connection_config.get_api_key()
        timeout_seconds = self.connection_config.request_timeout.total_seconds()
        timeout = httpx.Timeout(timeout_seconds)

        headers = apply_default_lifecycle_api_key(
            {
                "Accept": "application/json",
                "User-Agent": self.connection_config.user_agent,
                **self.connection_config.headers,
            },
            api_key,
        )

        self._client = AuthenticatedClient(
            base_url=self.connection_config.get_base_url(),
            token=resolve_lifecycle_api_key(headers, api_key),
            prefix="",
            auth_header_name="OPEN-SANDBOX-API-KEY",
            timeout=timeout,
            follow_redirects=self.connection_config.follow_redirects,
        )
        self._httpx_client = httpx.AsyncClient(
            base_url=self.connection_config.get_base_url(),
            headers=headers,
            timeout=timeout,
            transport=non_closing_async_transport(self.connection_config.transport),
            **build_async_redirect_client_options(
                self.connection_config,
                self.connection_config.get_base_url(),
            ),
        )
        self._client.set_async_httpx_client(self._httpx_client)

    async def aclose(self) -> None:
        """Close the adapter-owned HTTP client without closing shared transport."""
        await self._httpx_client.aclose()

    async def _get_client(self):
        return self._client

    async def get_context(self, sandbox_id: str) -> DiagnosticContext:
        try:
            from opensandbox.api.diagnostic.api.diagnostics import (
                get_sandboxes_sandbox_id_diagnostics_context,
            )
            from opensandbox.api.diagnostic.models import DiagnosticContextResponse

            response = (
                await get_sandboxes_sandbox_id_diagnostics_context.asyncio_detailed(
                    sandbox_id=sandbox_id,
                    client=await self._get_client(),
                )
            )
            operation = f"Get diagnostic context for sandbox {sandbox_id}"
            handle_api_error(response, operation)
            parsed = require_parsed(response, DiagnosticContextResponse, operation)
            return DiagnosticContext.model_validate(parsed.to_dict())
        except Exception as e:
            logger.debug(
                "Failed to get diagnostic context for sandbox %s",
                sandbox_id,
                exc_info=e,
            )
            raise ExceptionConverter.to_sandbox_exception(e) from e

    async def get_logs(
        self,
        sandbox_id: str,
        scope: str,
    ) -> DiagnosticContent:
        try:
            from opensandbox.api.diagnostic.api.diagnostics import (
                get_sandboxes_sandbox_id_diagnostics_logs,
            )
            from opensandbox.api.diagnostic.models import DiagnosticContentResponse

            response_obj = (
                await get_sandboxes_sandbox_id_diagnostics_logs.asyncio_detailed(
                    sandbox_id=sandbox_id,
                    client=await self._get_client(),
                    scope=scope,
                )
            )
            handle_api_error(
                response_obj, f"Get diagnostic logs for sandbox {sandbox_id}"
            )
            parsed = require_parsed(
                response_obj,
                DiagnosticContentResponse,
                f"Get diagnostic logs for sandbox {sandbox_id}",
            )
            return DiagnosticModelConverter.to_diagnostic_content(parsed)
        except Exception as e:
            logger.debug(
                f"Failed to get diagnostic logs for sandbox {sandbox_id}", exc_info=e
            )
            raise ExceptionConverter.to_sandbox_exception(e) from e

    async def get_events(
        self,
        sandbox_id: str,
        scope: str,
    ) -> DiagnosticContent:
        try:
            from opensandbox.api.diagnostic.api.diagnostics import (
                get_sandboxes_sandbox_id_diagnostics_events,
            )
            from opensandbox.api.diagnostic.models import DiagnosticContentResponse

            response_obj = (
                await get_sandboxes_sandbox_id_diagnostics_events.asyncio_detailed(
                    sandbox_id=sandbox_id,
                    client=await self._get_client(),
                    scope=scope,
                )
            )
            handle_api_error(
                response_obj, f"Get diagnostic events for sandbox {sandbox_id}"
            )
            parsed = require_parsed(
                response_obj,
                DiagnosticContentResponse,
                f"Get diagnostic events for sandbox {sandbox_id}",
            )
            return DiagnosticModelConverter.to_diagnostic_content(parsed)
        except Exception as e:
            logger.debug(
                f"Failed to get diagnostic events for sandbox {sandbox_id}", exc_info=e
            )
            raise ExceptionConverter.to_sandbox_exception(e) from e
