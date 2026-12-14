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
Sandbox management interface for administrative operations.

This module provides a centralized interface for managing sandbox instances,
enabling administrative operations and sandbox discovery following the Kotlin SDK pattern.
"""

import logging
from datetime import datetime, timedelta, timezone
from typing import Literal

from opensandbox._httpx import aclose_services
from opensandbox.adapters.factory import AdapterFactory
from opensandbox.config import ConnectionConfig
from opensandbox.exceptions import InvalidArgumentException
from opensandbox.models.diagnostics import DiagnosticContent, DiagnosticContext
from opensandbox.models.sandboxes import (
    CreateSnapshotRequest,
    PagedSandboxInfos,
    PagedSnapshotInfos,
    SandboxFilter,
    SandboxInfo,
    SandboxRenewResponse,
    SnapshotFilter,
    SnapshotInfo,
)
from opensandbox.models.templates import (
    CreateTemplateRequest,
    PagedTemplateInfos,
    TemplateFilter,
    TemplateInfo,
)
from opensandbox.services.diagnostics import Diagnostics
from opensandbox.services.sandbox import Sandboxes

logger = logging.getLogger(__name__)


class SandboxManager:
    """
    Sandbox management interface for administrative operations and monitoring sandbox instances.

    This class provides a centralized interface for managing sandbox instances,
    enabling administrative operations and sandbox discovery.
    It focuses on high-level management operations rather than individual sandbox interactions.

    Key Features:

    - **Sandbox Discovery**: List and filter sandbox instances by various criteria
    - **Administrative Operations**: Individual sandbox management operations
    - **Connection Pool Management**: Efficient HTTP client reuse for multiple operations

    Usage Example:

    ```python
    # Create manager
    manager = await SandboxManager.create(connection_config=connection_config)

    # List all running sandboxes
    running_sandboxes = await manager.list_sandbox_infos(
        SandboxFilter(states=["RUNNING"])
    )

    # Individual operations
    sandbox_id = "sandbox-id"
    await manager.get_sandbox_info(sandbox_id)
    await manager.pause_sandbox(sandbox_id)
    await manager.resume_sandbox(sandbox_id)
    await manager.kill_sandbox(sandbox_id)

    # Cleanup
    await manager.close()
    ```

    **Note**: This class is designed for administrative operations.
    For individual sandbox interactions, use the Sandbox class directly.
    """

    def __init__(
        self,
        sandbox_service: Sandboxes,
        connection_config: ConnectionConfig,
        diagnostics_service: Diagnostics | None = None,
    ) -> None:
        """
        Internal constructor for SandboxManager.

        Note: Use SandboxManager.create() instead.

        Args:
            sandbox_service: Service for sandbox operations
            connection_config: Connection configuration (shared transport, headers, timeouts)
            diagnostics_service: Optional service for sandbox diagnostics
        """
        self._sandbox_service = sandbox_service
        self._connection_config = connection_config
        self._diagnostics_service = (
            diagnostics_service
            or AdapterFactory(connection_config).create_diagnostics_service()
        )

    @property
    def connection_config(self) -> ConnectionConfig:
        """Provides access to the connection configuration (including shared transport)."""
        return self._connection_config

    @classmethod
    async def create(
        cls, connection_config: ConnectionConfig | None = None
    ) -> "SandboxManager":
        """
        Creates a SandboxManager instance with the provided configuration.

        Args:
            connection_config: Connection configuration for the manager.
                             If None, default configuration will be used.

        Returns:
            SandboxManager: Configured sandbox manager instance
        """
        config = (connection_config or ConnectionConfig()).with_transport_if_missing()
        factory = AdapterFactory(config)
        created_services: list[object] = []
        try:
            sandbox_service = factory.create_sandbox_service()
            created_services.append(sandbox_service)
            diagnostics_service = factory.create_diagnostics_service()
            created_services.append(diagnostics_service)
            return cls(sandbox_service, config, diagnostics_service)
        except BaseException:
            await aclose_services(
                created_services, log=logger, context="sandbox manager"
            )
            await config.close_transport_if_owned()
            raise

    async def list_sandbox_infos(self, filter: SandboxFilter) -> PagedSandboxInfos:
        """
        List sandboxes with filtering options.

        Args:
            filter: Filter criteria for sandbox listing

        Returns:
            Paged sandbox information matching the filter criteria

        Raises:
            SandboxException: if the operation fails
        """
        return await self._sandbox_service.list_sandboxes(filter)

    async def get_sandbox_info(self, sandbox_id: str) -> SandboxInfo:
        """
        Get information for a single sandbox by its ID.

        Args:
            sandbox_id: Sandbox ID to retrieve information for

        Returns:
            SandboxInfo for the specified sandbox

        Raises:
            SandboxException: if the operation fails
        """
        logger.debug(f"Getting info for sandbox: {sandbox_id}")
        return await self._sandbox_service.get_sandbox_info(sandbox_id)

    async def get_diagnostic_context(self, sandbox_id: str) -> DiagnosticContext:
        """Get backend routing context without connecting to execd."""
        return await self._diagnostics_service.get_context(sandbox_id)

    async def get_diagnostic_logs(
        self,
        sandbox_id: str,
        scope: str,
    ) -> DiagnosticContent:
        """
        Get diagnostic log content for a sandbox by ID.

        Args:
            sandbox_id: Sandbox ID to retrieve diagnostics for
            scope: Required diagnostic scope such as "container", "lifecycle", or "all".
        """
        return await self._diagnostics_service.get_logs(sandbox_id, scope)

    async def get_diagnostic_events(
        self,
        sandbox_id: str,
        scope: str,
    ) -> DiagnosticContent:
        """
        Get diagnostic event content for a sandbox by ID.

        Args:
            sandbox_id: Sandbox ID to retrieve diagnostics for
            scope: Required diagnostic scope such as "runtime", "lifecycle", or "all".
        """
        return await self._diagnostics_service.get_events(sandbox_id, scope)

    async def patch_sandbox_metadata(
        self, sandbox_id: str, patch: dict[str, str | None]
    ) -> SandboxInfo:
        """
        Patch metadata for a sandbox.

        String values add or replace keys; None deletes keys.
        """
        logger.info(f"Patching metadata for sandbox: {sandbox_id}")
        return await self._sandbox_service.patch_sandbox_metadata(sandbox_id, patch)

    async def kill_sandbox(self, sandbox_id: str) -> None:
        """
        Request irreversible termination of the remote sandbox. Returns when
        deletion is accepted; runtime cleanup may continue afterward.

        Args:
            sandbox_id: Sandbox ID to terminate

        Raises:
            SandboxException: if the operation fails
        """
        logger.info(f"Terminating sandbox: {sandbox_id}")
        await self._sandbox_service.kill_sandbox(sandbox_id)
        logger.info(f"Sandbox deletion accepted: {sandbox_id}")

    async def renew_sandbox(
        self, sandbox_id: str, timeout: timedelta | None
    ) -> SandboxRenewResponse:
        """
        Renew expiration time for a single sandbox, or pass None for manual cleanup.

        When a positive duration is provided, the new expiration time is set to the
        current time plus that duration. Passing None clears automatic expiration
        and transitions the sandbox to manual cleanup mode.

        Args:
            sandbox_id: Sandbox ID to renew
            timeout: Duration to add to the current time to set the new expiration,
                or None to disable automatic expiration (manual cleanup mode)

        Raises:
            InvalidArgumentException: if timeout is non-positive
            SandboxException: if the operation fails
        """
        if timeout is None:
            logger.info(
                f"Clearing automatic expiration for sandbox {sandbox_id} (manual cleanup mode)"
            )
            return await self._sandbox_service.renew_sandbox_expiration(
                sandbox_id, None
            )
        if timeout <= timedelta(0):
            raise InvalidArgumentException(
                f"timeout must be a positive timedelta or None, got {timeout}"
            )
        # Use timezone-aware UTC datetime to avoid cross-timezone ambiguity.
        new_expiration = datetime.now(timezone.utc) + timeout
        logger.info(f"Renew expiration for sandbox {sandbox_id} to {new_expiration}")
        return await self._sandbox_service.renew_sandbox_expiration(
            sandbox_id, new_expiration
        )

    async def pause_sandbox(self, sandbox_id: str) -> None:
        """
        Pause a single sandbox while preserving its state.

        Args:
            sandbox_id: Sandbox ID to pause

        Raises:
            SandboxException: if the operation fails
        """
        logger.info(f"Pausing sandbox: {sandbox_id}")
        await self._sandbox_service.pause_sandbox(sandbox_id)

    async def resume_sandbox(
        self, sandbox_id: str, *, timeout: timedelta | None = None
    ) -> None:
        """
        Resume a previously paused sandbox.

        Args:
            sandbox_id: Sandbox ID to resume
            timeout: Optional Fast Sandbox lifetime after resume, in whole seconds.

        Raises:
            SandboxException: if the operation fails
        """
        logger.info(f"Resuming sandbox: {sandbox_id}")
        if timeout is None:
            await self._sandbox_service.resume_sandbox(sandbox_id)
        else:
            await self._sandbox_service.resume_sandbox(sandbox_id, timeout=timeout)

    async def create_snapshot(
        self,
        sandbox_id: str,
        name: str | None = None,
        mode: Literal["full", "rootfsOnly"] | None = None,
    ) -> SnapshotInfo:
        """Create a snapshot from a sandbox.

        ``mode`` selects what the snapshot persists; see
        :meth:`Sandbox.create_snapshot`.
        """
        return await self._sandbox_service.create_snapshot(
            sandbox_id, CreateSnapshotRequest(name=name, mode=mode)
        )

    async def get_snapshot(self, snapshot_id: str) -> SnapshotInfo:
        """Get information for a snapshot by id."""
        return await self._sandbox_service.get_snapshot(snapshot_id)

    async def list_snapshots(self, filter: SnapshotFilter) -> PagedSnapshotInfos:
        """List snapshots with filtering options."""
        return await self._sandbox_service.list_snapshots(filter)

    async def delete_snapshot(self, snapshot_id: str) -> None:
        """Delete a snapshot by id."""
        await self._sandbox_service.delete_snapshot(snapshot_id)

    async def create_template(self, request: CreateTemplateRequest) -> TemplateInfo:
        """
        Create a fsb template (golden-image build).

        The build is asynchronous: the response starts at
        ``status.phase: Pending``; poll ``get_template`` until ``Succeeded``.
        """
        return await self._sandbox_service.create_template(request)

    async def get_template(self, template_id: str) -> TemplateInfo:
        """Get a template with its latest build status by id."""
        return await self._sandbox_service.get_template(template_id)

    async def list_templates(self, filter: TemplateFilter) -> PagedTemplateInfos:
        """List templates with metadata filtering and pagination options."""
        return await self._sandbox_service.list_templates(filter)

    async def delete_template(self, template_id: str) -> None:
        """Delete a template by id. Running sandboxes are unaffected."""
        await self._sandbox_service.delete_template(template_id)

    async def close(self) -> None:
        """
        Close local resources associated with this sandbox manager.

        This method closes HTTP client resources and other local resources.

        Note: This method logs errors but does not raise exceptions to avoid
        issues in context manager cleanup.
        """
        try:
            await aclose_services(
                (self._sandbox_service, self._diagnostics_service),
                log=logger,
                context="sandbox manager",
            )
        finally:
            try:
                # Close transport only when SDK owns it (default transport).
                await self._connection_config.close_transport_if_owned()
            except Exception as e:
                logger.warning(
                    f"Error closing resources for sandbox manager: {e}", exc_info=True
                )

    async def __aenter__(self) -> "SandboxManager":
        """Async context manager entry."""
        return self

    async def __aexit__(
        self,
        exc_type: type[BaseException] | None,
        exc_val: BaseException | None,
        exc_tb: object,
    ) -> None:
        """Async context manager exit."""
        await self.close()
