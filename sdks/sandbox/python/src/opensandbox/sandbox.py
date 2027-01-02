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
Main Sandbox client implementation.
"""

import asyncio
import logging
import time
from collections.abc import Awaitable, Callable, Iterator
from contextlib import AsyncExitStack
from dataclasses import dataclass, field
from datetime import datetime, timedelta, timezone
from typing import Any, Literal, TypeVar

from opensandbox._httpx import aclose_services
from opensandbox.adapters.factory import AdapterFactory
from opensandbox.config import ConnectionConfig
from opensandbox.constants import DEFAULT_EGRESS_PORT, DEFAULT_EXECD_PORT
from opensandbox.exceptions import (
    InvalidArgumentException,
    SandboxApiException,
    SandboxException,
    SandboxInternalException,
)
from opensandbox.internal.fork import (
    ignore_not_found,
    is_snapshot_delete_conflict,
    snapshot_budget,
    snapshot_delete_budget,
    snapshot_ready,
    validate_fork,
)
from opensandbox.internal.lifecycle_metrics import report_sandbox_create_metric
from opensandbox.internal.readiness import (
    ReadinessBudget,
    validate_polling_interval,
    validate_ready_timeout,
)
from opensandbox.manager import SandboxManager
from opensandbox.models.diagnostics import DiagnosticContent, DiagnosticContext
from opensandbox.models.sandboxes import (
    CreateSnapshotRequest,
    CredentialProxyConfig,
    IdlePolicy,
    NetworkPolicy,
    NetworkRule,
    PlatformSpec,
    SandboxCreateResponse,
    SandboxEndpoint,
    SandboxImageSpec,
    SandboxInfo,
    SandboxLifecycle,
    SandboxMetrics,
    SandboxOrigin,
    SandboxRenewResponse,
    SnapshotInfo,
    Volume,
)
from opensandbox.services import (
    Commands,
    CredentialVault,
    Diagnostics,
    Egress,
    Filesystem,
    Health,
    IsolationService,
    Metrics,
    Sandboxes,
)

logger = logging.getLogger(__name__)

_T = TypeVar("_T")


async def _gather_fail_fast(*awaitables: Awaitable[_T]) -> list[_T]:
    """Await concurrent coroutines, cancelling the rest once one fails.

    ``asyncio.gather`` propagates the first exception without cancelling the
    sibling coroutines, so a permanently failing endpoint lookup (401/403 or a
    non-retryable 404) would leave the sibling endpoint's retry loop polling
    until the shared readiness deadline, issuing requests against a sandbox
    that ``create`` is about to clean up. Cancel and await the remaining
    tasks on the first failure (including cancellation of this task), then
    let the original exception propagate. Python 3.10 compatible; no
    ``asyncio.TaskGroup`` (3.11+).
    """
    tasks = [asyncio.ensure_future(awaitable) for awaitable in awaitables]
    try:
        # Cancel children only in the handler below. Otherwise gather can cancel
        # them first and a second cancel can interrupt an in-flight rollback.
        return list(await asyncio.gather(*(asyncio.shield(task) for task in tasks)))
    except BaseException:
        for task in tasks:
            if not task.done():
                task.cancel()
        # return_exceptions suppresses the siblings' CancelledError (and any
        # concurrent failure) so the original exception is the one re-raised.
        await asyncio.gather(*tasks, return_exceptions=True)
        raise


class Sandbox:
    """
    Sandbox lifecycle, filesystem, command execution, and monitoring.

    Custom health checks and transports must not block the event loop. Readiness
    timeout requests cancellation, but custom code that suppresses it may continue.

    Usage Example:

    ```python
    from opensandbox.models.sandboxes import SandboxImageSpec, SandboxImageAuth
    from opensandbox.models.execd import RunCommandOpts

    # Create with simple image (positional argument)
    sandbox = await Sandbox.create(
        "python:3.11",
        resource={"cpu": "1", "memory": "500Mi"},
        timeout=timedelta(minutes=30)
    )

    # Or with private registry auth
    sandbox = await Sandbox.create(
        SandboxImageSpec(
            "my-registry.com/my-image:latest",
            auth=SandboxImageAuth(username="user", password="pass")
        ),
    )

    # Use the sandbox
    await sandbox.files.write_file("script.py", "print('Hello World')")
    result = await sandbox.commands.run("python script.py")
    print(result.logs.stdout[0].text)  # Output: Hello World

    # Always terminate the remote sandbox and close local resources
    await sandbox.destroy()
    ```
    """

    def __init__(
        self,
        sandbox_id: str,
        sandbox_service: Sandboxes,
        filesystem_service: Filesystem,
        command_service: Commands,
        health_service: Health,
        metrics_service: Metrics,
        egress_service: Egress,
        connection_config: ConnectionConfig,
        diagnostics_service: Diagnostics | None = None,
        isolated_service: IsolationService | None = None,
        custom_health_check: Callable[["Sandbox"], Awaitable[bool]] | None = None,
        origin: str = SandboxOrigin.UNKNOWN,
    ) -> None:
        """
        Internal constructor for Sandbox. Use Sandbox.create() or Sandbox.connect() instead.
        """
        self.id = sandbox_id
        self._sandbox_service = sandbox_service
        self._filesystem_service = filesystem_service
        self._command_service = command_service
        self._health_service = health_service
        self._metrics_service = metrics_service
        self._egress_service = egress_service
        self._connection_config = connection_config
        self._diagnostics_service = (
            diagnostics_service
            or AdapterFactory(connection_config).create_diagnostics_service()
        )
        self._custom_health_check = custom_health_check
        self._isolated_service = isolated_service
        self._origin = origin

    @property
    def origin(self) -> str:
        """Origin of this sandbox (see :class:`SandboxOrigin`).

        ``template`` when the sandbox runs on a fsb golden-image template:
        set locally by ``create_from_template``, and reported by the
        server's ``OPEN-SANDBOX-ORIGIN`` response header otherwise (also
        honored for snapshot restores, which boot the template's published
        artifact set). ``unknown`` for everything else.

        Template-backed sandboxes route egress policy operations through
        the lifecycle control plane
        (``/sandboxes/{sandboxId}/networkpolicy``) instead of the
        sandbox-side egress sidecar.
        """
        return self._origin

    @property
    def isolation(self) -> IsolationService:
        """Provides access to namespace-isolated session operations (OSEP-0013)."""
        if self._isolated_service is None:
            raise SandboxInternalException("isolated service not initialized")
        return self._isolated_service

    @property
    def files(self) -> Filesystem:
        return self._filesystem_service

    def files_with_identity(self, uid: int, gid: int) -> Filesystem:
        """Return a separate filesystem client running as the given Linux UID/GID.

        Requires identity-aware Execd. Unsupported servers fail without falling
        back to the default identity. The existing files client is unchanged.
        """
        from opensandbox.adapters.filesystem_adapter import FilesystemAdapter

        if not isinstance(self._filesystem_service, FilesystemAdapter):
            raise NotImplementedError(
                "The selected filesystem adapter does not support execution identity"
            )
        return self._filesystem_service.with_identity(uid, gid)

    @property
    def commands(self) -> Commands:
        return self._command_service

    @property
    def metrics(self) -> Metrics:
        return self._metrics_service

    @property
    def credential_vault(self) -> CredentialVault:
        """
        Provides access to sandbox-scoped Credential Vault operations.

        Sidecar-backed sandboxes write straight to the egress sidecar.
        Template-backed sandboxes route through the lifecycle server, which
        relays vault revisions to the egress-held vault (OSEP-0022): the ack
        is synchronous and values never appear on any read. A ``412`` patch
        failure means another writer won the revision — re-read and retry
        with the fresh ``expected_revision``.
        """
        return self._egress_service

    @property
    def diagnostics(self) -> Diagnostics:
        return self._diagnostics_service

    @property
    def connection_config(self) -> ConnectionConfig:
        """Provides access to the connection configuration (including shared transport)."""
        return self._connection_config

    async def get_info(self) -> SandboxInfo:
        """
        Get the current status of this sandbox.

        Returns:
            Current sandbox status including state and metadata

        Raises:
            SandboxException: if status cannot be retrieved
        """
        return await self._sandbox_service.get_sandbox_info(self.id)

    async def get_endpoint(self, port: int) -> SandboxEndpoint:
        """
        Get a specific network endpoint for this sandbox.

        Args:
            port: The port number to get the endpoint for

        Returns:
            Endpoint information including connection details

        Raises:
            SandboxException: if endpoint cannot be retrieved
        """
        return await self._sandbox_service.get_sandbox_endpoint(
            self.id, port, self.connection_config.use_server_proxy
        )

    async def get_signed_endpoint(self, port: int, expires: int) -> SandboxEndpoint:
        """
        Get a signed endpoint URL with an OSEP-0011 route token.

        Args:
            port: The port number to get the endpoint for
            expires: Unix epoch seconds for the signed route token expiry

        Returns:
            Endpoint information with a signed URL

        Raises:
            SandboxException: if endpoint cannot be retrieved
        """
        return await self._sandbox_service.get_signed_sandbox_endpoint(
            self.id, port, expires, self.connection_config.use_server_proxy
        )

    async def get_metrics(self) -> SandboxMetrics:
        """
        Get the current resource usage metrics for this sandbox.

        Returns:
            Current sandbox metrics including CPU, memory, and I/O statistics

        Raises:
            SandboxException: if metrics cannot be retrieved
        """
        return await self._metrics_service.get_metrics(self.id)

    async def get_diagnostic_context(self) -> DiagnosticContext:
        """Get the sandbox's runtime backend and diagnostic identifiers."""
        return await self._diagnostics_service.get_context(self.id)

    async def get_diagnostic_logs(self, scope: str) -> DiagnosticContent:
        """
        Get diagnostic log content for this sandbox.

        Args:
            scope: Required diagnostic scope such as "container", "lifecycle", or "all".
        """
        return await self._diagnostics_service.get_logs(self.id, scope)

    async def get_diagnostic_events(self, scope: str) -> DiagnosticContent:
        """
        Get diagnostic event content for this sandbox.

        Args:
            scope: Required diagnostic scope such as "runtime", "lifecycle", or "all".
        """
        return await self._diagnostics_service.get_events(self.id, scope)

    async def renew(self, timeout: timedelta) -> SandboxRenewResponse:
        """
        Set the sandbox expiration time.

        The new expiration time will be set to the current time plus the provided duration.
        This may shorten or extend the remaining lifetime. The creation-time
        server timeout limit does not apply.

        Args:
            timeout: Duration to add to the current time to set the new expiration

        Returns:
            Renew response including the new expiration time.

        Raises:
            SandboxException: if the operation fails
        """
        # Use timezone-aware UTC datetime to avoid cross-timezone ambiguity.
        new_expiration = datetime.now(timezone.utc) + timeout
        logger.info(
            f"Renewing sandbox {self.id} timeout, estimated expiration: {new_expiration}"
        )
        return await self._sandbox_service.renew_sandbox_expiration(
            self.id, new_expiration
        )

    async def patch_metadata(self, patch: dict[str, str | None]) -> SandboxInfo:
        """
        Patch sandbox metadata.

        String values add or replace keys; None deletes keys.
        """
        return await self._sandbox_service.patch_sandbox_metadata(self.id, patch)

    async def create_snapshot(
        self,
        name: str | None = None,
        mode: Literal["full", "rootfsOnly"] | None = None,
    ) -> SnapshotInfo:
        """Create a persistent snapshot from this sandbox.

        ``"full"`` (default) captures the filesystem on Docker and Kubernetes
        and also captures memory and processes on Fast Sandbox. Fast Sandbox
        supports ``"rootfsOnly"`` to boot from the writable filesystem and
        re-run the entrypoint.
        """
        return await self._sandbox_service.create_snapshot(
            self.id, CreateSnapshotRequest(name=name, mode=mode)
        )

    async def fork(
        self,
        count: int = 1,
        *,
        max_concurrency: int = 4,
        timeout: timedelta | None = timedelta(minutes=10),
        ready_timeout: timedelta = timedelta(minutes=2),
        resource: dict[str, str] | None = None,
        mode: Literal["full", "rootfsOnly"] | None = None,
        network_policy: NetworkPolicy | None = None,
        secure_access: bool = False,
        extensions: dict[str, str] | None = None,
    ) -> "SandboxFork":
        """Capture once and restore up to ``max_concurrency`` branches at a time.

        Iteration yields a sandbox or a SandboxException per requested branch,
        in request order. Snapshot errors raise before any branches start.
        Call ``await forks.destroy()`` to release the branches and shared snapshot.

        See :meth:`create_snapshot` for runtime-specific capture modes.
        Set network and access policies explicitly for the new sandboxes.
        ``timeout`` controls each branch's lifetime. ``ready_timeout`` applies
        separately to snapshot readiness and to each branch's readiness.
        """
        validate_fork(count, max_concurrency, ready_timeout, extensions)
        config = self.connection_config
        if config.owns_transport:
            # Each branch must outlive the parent and its siblings' HTTP pools.
            config = config.model_copy(update={"transport": None})
        snapshot = await self.create_snapshot(mode=mode)
        snapshot_id = snapshot.id
        limit = asyncio.Semaphore(max_concurrency)
        created: list[Sandbox] = []

        async def restore() -> Sandbox | SandboxException:
            async with limit:
                try:
                    branch = await Sandbox.create(
                        snapshot_id=snapshot_id,
                        timeout=timeout,
                        ready_timeout=ready_timeout,
                        resource=resource,
                        inherit_snapshot_resources=mode == "rootfsOnly",
                        network_policy=network_policy,
                        secure_access=secure_access,
                        extensions=extensions,
                        connection_config=config,
                    )
                except SandboxException as error:
                    return error
                created.append(branch)
                return branch

        try:
            with snapshot_budget(snapshot_id, ready_timeout) as budget:
                while not snapshot_ready(snapshot):
                    await asyncio.sleep(min(budget.interval, budget.remaining()))
                    snapshot = await budget.run(
                        lambda: self._sandbox_service.get_snapshot(snapshot_id)
                    )

            results = tuple(await _gather_fail_fast(*(restore() for _ in range(count))))
            return SandboxFork(snapshot_id, results, config)
        except BaseException:
            try:
                if snapshot.status.state == "Ready":
                    await SandboxFork(snapshot_id, tuple(created), config).destroy()
                else:
                    # Do not start another wait after snapshot readiness timed out.
                    with ignore_not_found():
                        await self._sandbox_service.delete_snapshot(snapshot_id)
            except Exception:
                logger.warning(
                    "Failed to clean up fork of snapshot %s", snapshot_id, exc_info=True
                )
            raise

    async def get_egress_policy(self) -> NetworkPolicy:
        """
        Get current egress policy for this sandbox.
        """
        return await self._egress_service.get_policy()

    async def patch_egress_rules(self, rules: list[NetworkRule]) -> None:
        """Replace matching (case-insensitive target, sorted ports) scopes; first patch rule wins, defaultAction stays."""
        await self._egress_service.patch_rules(rules)

    async def delete_egress_rules(self, targets: list[str]) -> None:
        """Delete by target (domain, wildcard, IP, CIDR, or empty for port-only rules); misses/defaultAction stay unchanged."""
        await self._egress_service.delete_rules(targets)

    async def pause(self) -> None:
        """
        Pause the sandbox while preserving its state.

        The sandbox will transition to PAUSED state and can be resumed later.
        All running processes will be suspended.

        Raises:
            SandboxException: if pause operation fails
        """
        logger.info(f"Pausing sandbox: {self.id}")
        # Clear old routes now. On success the adapter invalidates overlapping lookups.
        self._sandbox_service.invalidate_endpoint_cache(self.id)
        await self._sandbox_service.pause_sandbox(self.id)

    async def kill(self) -> None:
        """
        Request irreversible termination of the remote sandbox. Returns when
        deletion is accepted; runtime cleanup may continue afterward.

        Note: This method does NOT close the local resources. Use close() or
        async context manager to clean up local resources.

        Raises:
            SandboxException: if termination fails
        """
        logger.info(f"Killing sandbox: {self.id}")
        # Clear old routes now. On success the adapter invalidates overlapping lookups.
        self._sandbox_service.invalidate_endpoint_cache(self.id)
        await self._sandbox_service.kill_sandbox(self.id)

    async def close(self) -> None:
        """
        Close local resources associated with this sandbox.

        This method closes HTTP client resources and other local resources.
        It does NOT terminate the remote sandbox instance. Call kill() first
        if you want to terminate the remote sandbox.

        Note: This method logs errors but does not raise exceptions to avoid
        issues in context manager cleanup.
        """
        try:
            await aclose_services(
                (
                    self._sandbox_service,
                    self._filesystem_service,
                    self._command_service,
                    self._health_service,
                    self._metrics_service,
                    self._egress_service,
                    self._diagnostics_service,
                    self._isolated_service,
                ),
                log=logger,
                context=f"sandbox {self.id}",
            )
        finally:
            try:
                await self._connection_config.close_transport_if_owned()
                logger.debug(f"Closed resources for sandbox {self.id}")
            except Exception as e:
                logger.warning(
                    f"Error closing resources for sandbox {self.id}: {e}", exc_info=True
                )

    async def destroy(self) -> None:
        """
        Terminate the remote sandbox and close local resources.

        Local resources are always closed, even if terminating the remote sandbox
        fails. Any termination error is re-raised after local cleanup completes.

        Raises:
            SandboxException: if termination fails
        """
        try:
            await self.kill()
        finally:
            await self.close()

    async def is_healthy(self) -> bool:
        """
        Check if the sandbox is healthy and responsive.

        Returns:
            True if sandbox is healthy, False otherwise
        """
        if self._custom_health_check:
            return await self._custom_health_check(self)
        return await self._ping()

    async def _ping(self) -> bool:
        """Check if the sandbox is alive."""
        try:
            return await self._health_service.ping(self.id)
        except Exception:
            return False

    async def _probe_health(self) -> bool:
        """Probe readiness without hiding authentication failures."""
        if self._custom_health_check:
            return await self._custom_health_check(self)
        return await self._health_service.ping(self.id)

    async def check_ready(
        self,
        timeout: timedelta,
        polling_interval: timedelta,
    ) -> None:
        """
        Wait for the sandbox to pass health checks with polling.

        Args:
            timeout: Maximum time to wait for health check to pass
            polling_interval: Time between health check attempts

        Raises:
            SandboxReadyTimeoutException: if health check doesn't pass within timeout
            SandboxException: if health check fails
        """
        await self._check_ready(ReadinessBudget(timeout, polling_interval))

    async def _check_ready(self, budget: ReadinessBudget) -> None:
        context = (
            f"ConnectionConfig(domain={self.connection_config.get_domain()}, "
            f"use_server_proxy={self.connection_config.use_server_proxy})"
        )
        # Fast-fail on 401/403 applies only to the built-in /ping probe: a custom
        # health_check may legitimately poll an app whose authorization becomes
        # available asynchronously, so it keeps the retry-until-deadline behavior.
        await budget.health(
            self._probe_health,
            context,
            auth_fail_fast=self._custom_health_check is None,
        )

    @classmethod
    async def create(
        cls,
        image: SandboxImageSpec | str | None = None,
        *,
        snapshot_id: str | None = None,
        timeout: timedelta | None = timedelta(minutes=10),
        ready_timeout: timedelta = timedelta(seconds=30),
        env: dict[str, str] | None = None,
        metadata: dict[str, str] | None = None,
        resource: dict[str, str] | None = None,
        inherit_snapshot_resources: bool = False,
        resource_requests: dict[str, str] | None = None,
        platform: PlatformSpec | None = None,
        network_policy: NetworkPolicy | None = None,
        credential_proxy: CredentialProxyConfig | None = None,
        extensions: dict[str, str] | None = None,
        secure_access: bool = False,
        entrypoint: list[str] | None = None,
        volumes: list[Volume] | None = None,
        connection_config: ConnectionConfig | None = None,
        health_check: Callable[["Sandbox"], Awaitable[bool]] | None = None,
        health_check_polling_interval: timedelta = timedelta(milliseconds=200),
        skip_health_check: bool = False,
        lifecycle: SandboxLifecycle | None = None,
    ) -> "Sandbox":
        """
        Create a new sandbox instance with the specified configuration.

        Args:
            image: Container image specification including image reference and optional auth
            timeout: Maximum sandbox lifetime. Pass None to require explicit cleanup.
            ready_timeout: Positive budget for endpoint publication and health checks after creation.
            env: Environment variables for the sandbox
            metadata: Custom metadata for the sandbox
            resource: Resource limits (CPU, memory, etc.)
            network_policy: Optional outbound network policy (egress).
            credential_proxy: Optional Credential Vault proxy startup settings.
            extensions: Opaque extension parameters passed through to the server as-is.
                Prefer namespaced keys (e.g. ``storage.id``).
            secure_access: Whether to enable secured access for sandbox endpoints.
            entrypoint: Command to run as entrypoint
            volumes: Optional list of volume mounts for persistent storage.
                Each volume specifies a backend (host path, PVC, or OSSFS) and mount configuration.
            connection_config: Connection configuration
            health_check: Custom async health check function
            health_check_polling_interval: Polling interval used while waiting for endpoint publication and readiness/health.
            skip_health_check: Skip health checks; endpoint publication is still awaited.
            lifecycle: Optional pre-start and periodic lifecycle hooks.

        Returns:
            Fully configured and ready Sandbox instance

        Raises:
            InvalidArgumentException: if ready_timeout is not positive
            SandboxException: if sandbox creation or initialization fails
        """
        extensions = extensions or {}
        if extensions.get("poolRef", "").strip():
            if (snapshot_id or "").strip():
                raise InvalidArgumentException("snapshot_id cannot be used together with extensions.poolRef")
            snapshot_id = None
        elif (image is None) == (snapshot_id is None):
            raise InvalidArgumentException(
                "Specify exactly one of image or snapshot_id, or use extensions.poolRef for a pool allocation"
            )
        validate_ready_timeout(ready_timeout)
        if not skip_health_check:
            validate_polling_interval(health_check_polling_interval)
        if inherit_snapshot_resources and not snapshot_id:
            raise InvalidArgumentException("inherit_snapshot_resources requires a snapshot ID")

        config = (connection_config or ConnectionConfig()).with_transport_if_missing()
        env = env or {}
        metadata = metadata or {}
        if image is not None:
            entrypoint = entrypoint or ["tail", "-f", "/dev/null"]
        if (image is not None or snapshot_id is not None) and not inherit_snapshot_resources:
            resource = resource or {"cpu": "1", "memory": "2Gi"}

        if isinstance(image, str):
            image = SandboxImageSpec(image=image)

        startup_source = image.image if image is not None else snapshot_id
        timeout_log = (
            "manual-cleanup" if timeout is None else f"{timeout.total_seconds()}s"
        )
        logger.info(
            f"Creating sandbox with startup source: {startup_source} (timeout: {timeout_log})"
        )

        return await cls._launch(
            config=config,
            startup_source=startup_source,
            timeout=timeout,
            ready_timeout=ready_timeout,
            health_check=health_check,
            health_check_polling_interval=health_check_polling_interval,
            skip_health_check=skip_health_check,
            defer_egress_until_origin=image is None,
            create_call=lambda service: service.create_sandbox(
                spec=image,
                entrypoint=entrypoint,
                env=env,
                metadata=metadata,
                timeout=timeout,
                resource=resource,
                network_policy=network_policy,
                credential_proxy=credential_proxy,
                extensions=extensions,
                volumes=volumes,
                platform=platform,
                secure_access=secure_access,
                snapshot_id=snapshot_id,
                resource_requests=resource_requests,
                lifecycle=lifecycle,
            ),
        )

    @classmethod
    async def create_from_template(
        cls,
        template_id: str,
        *,
        timeout: timedelta,
        ready_timeout: timedelta = timedelta(seconds=30),
        env: dict[str, str] | None = None,
        metadata: dict[str, str] | None = None,
        network_policy: NetworkPolicy | None = None,
        extensions: dict[str, str] | None = None,
        idle_policy: IdlePolicy | None = None,
        volumes: list[Volume] | None = None,
        secure_access: bool = False,
        connection_config: ConnectionConfig | None = None,
        health_check: Callable[["Sandbox"], Awaitable[bool]] | None = None,
        health_check_polling_interval: timedelta = timedelta(milliseconds=200),
        skip_health_check: bool = False,
    ) -> "Sandbox":
        """
        Create a new sandbox from a ``Succeeded`` fsb template.

        Template mode fixes the workload shape on the server: the entrypoint,
        resources, platform and lifecycle hooks of the sandbox come from the
        template's golden image and cannot be overridden here. Only env,
        metadata, network policy, extensions, the control-plane
        ``idle_policy`` (OSEP-0024 ``lifecycle.idlePolicy``), and optional
        ``Volume.pvc`` ``volumes`` (experimental, on volume-enabled VirtIO-PCI
        Firecracker pools) may accompany the template id, and the timeout is
        required. Without ``env`` or
        ``extensions["bootstrap.execd.runtime-init"] = "enable"``, template
        creates remain compatible with legacy pools. Passing ``env`` requires
        that opt-in extension on a runtime-init-capable pool.

        Args:
            template_id: ID of a ``Succeeded`` fsb template (see
                ``SandboxManager.create_template``)
            timeout: Maximum sandbox lifetime (required in template mode)
            ready_timeout: Positive budget for endpoint publication and health checks after creation.
            env: Runtime environment overrides for new standard commands and
                bash/PTY sessions (requires ``extensions={"bootstrap.execd.runtime-init": "enable"}``);
                does not restart the entrypoint.
            metadata: Custom metadata for the sandbox
            network_policy: Optional outbound network policy (egress).
            extensions: Opaque extension parameters passed through to the server as-is.
                Prefer namespaced keys (e.g. ``storage.id``).
            idle_policy: Optional idle behavior (OSEP-0024, fast-sandbox only).
            volumes: Optional persistent ``Volume.pvc`` mounts (experimental,
                requires a volume-enabled Firecracker pool and VirtIO-PCI template).
            secure_access: Whether to enable secured access for sandbox endpoints.
            connection_config: Connection configuration
            health_check: Custom async health check function
            health_check_polling_interval: Polling interval used while waiting for endpoint publication and readiness/health.
            skip_health_check: Skip health checks; endpoint publication is still awaited.

        Returns:
            Fully configured and ready Sandbox instance

        Raises:
            InvalidArgumentException: if template_id is blank or ready_timeout is not positive
            SandboxException: if sandbox creation or initialization fails
        """
        if not template_id or not template_id.strip():
            raise InvalidArgumentException("Template ID must be specified")
        validate_ready_timeout(ready_timeout)
        if not skip_health_check:
            validate_polling_interval(health_check_polling_interval)

        config = (connection_config or ConnectionConfig()).with_transport_if_missing()
        logger.info(
            f"Creating sandbox from template: {template_id} "
            f"(timeout: {timeout.total_seconds()}s)"
        )

        return await cls._launch(
            config=config,
            startup_source=f"template:{template_id}",
            timeout=timeout,
            ready_timeout=ready_timeout,
            health_check=health_check,
            health_check_polling_interval=health_check_polling_interval,
            skip_health_check=skip_health_check,
            create_call=lambda service: service.create_sandbox_from_template(
                template_id=template_id,
                timeout=timeout,
                metadata=metadata,
                network_policy=network_policy,
                extensions=extensions,
                idle_policy=idle_policy,
                env=env,
                volumes=volumes,
                secure_access=secure_access,
            ),
            origin=SandboxOrigin.TEMPLATE,
        )

    @classmethod
    def _assemble(
        cls,
        *,
        sandbox_id: str,
        factory: AdapterFactory,
        sandbox_service: Sandboxes,
        execd_endpoint: SandboxEndpoint,
        egress_service: Egress,
        connection_config: ConnectionConfig,
        custom_health_check: Callable[["Sandbox"], Awaitable[bool]] | None,
        origin: str,
        created_services: list[object],
    ) -> "Sandbox":
        def track(service: Any) -> Any:
            created_services.append(service)
            return service

        return cls(
            sandbox_id=sandbox_id,
            sandbox_service=sandbox_service,
            filesystem_service=track(factory.create_filesystem_service(execd_endpoint)),
            command_service=track(factory.create_command_service(execd_endpoint)),
            health_service=track(factory.create_health_service(execd_endpoint)),
            metrics_service=track(factory.create_metrics_service(execd_endpoint)),
            egress_service=egress_service,
            diagnostics_service=track(factory.create_diagnostics_service()),
            isolated_service=track(
                factory.create_isolated_session_service(execd_endpoint)
            ),
            connection_config=connection_config,
            custom_health_check=custom_health_check,
            origin=origin,
        )

    @staticmethod
    async def _cleanup_failed_init(
        sandbox: "Sandbox | None",
        services: list[object],
        config: ConnectionConfig,
        context: str,
    ) -> None:
        if sandbox is not None:
            await sandbox.close()
        else:
            await aclose_services(services, log=logger, context=context)
            await config.close_transport_if_owned()

    @classmethod
    async def _launch(
        cls,
        *,
        config: ConnectionConfig,
        startup_source: str | None,
        timeout: timedelta | None,
        ready_timeout: timedelta,
        health_check: Callable[["Sandbox"], Awaitable[bool]] | None,
        health_check_polling_interval: timedelta,
        skip_health_check: bool,
        create_call: Callable[[Sandboxes], Awaitable[SandboxCreateResponse]],
        origin: str = SandboxOrigin.UNKNOWN,
        defer_egress_until_origin: bool = False,
    ) -> "Sandbox":
        """Shared create flow: create remote sandbox, gather endpoints, attach, verify readiness."""
        factory = AdapterFactory(config)
        sandbox_id: str | None = None
        sandbox_service: Sandboxes | None = None
        sandbox: Sandbox | None = None
        created_services: list[object] = []
        create_started = time.monotonic()

        try:
            sandbox_service = factory.create_sandbox_service()
            created_services.append(sandbox_service)
            response = await create_call(sandbox_service)
            sandbox_id = response.id

            budget_interval = (
                timedelta(milliseconds=200)
                if skip_health_check and health_check_polling_interval < timedelta(0)
                else health_check_polling_interval
            )
            budget = ReadinessBudget(ready_timeout, budget_interval)
            if origin == SandboxOrigin.TEMPLATE:
                # Template-backed (fsb) sandboxes have no sandbox-side egress
                # sidecar: policy operations go through the lifecycle control
                # plane.
                execd_endpoint = await budget.endpoint(
                    lambda: sandbox_service.get_sandbox_endpoint(
                        response.id, DEFAULT_EXECD_PORT, config.use_server_proxy
                    )
                )
                egress_service = factory.create_network_policy_service(response.id)
                created_services.append(egress_service)
            elif defer_egress_until_origin or response.id.startswith("fsb-"):
                # Snapshot restores and poolRef allocations may resolve to a
                # template-backed microVM without a sidecar on port 18080; probe
                # execd first so 18080 is skipped when origin is template
                # (matching SandboxSync._launch).
                execd_endpoint = await budget.endpoint(
                    lambda: sandbox_service.get_sandbox_endpoint(
                        response.id, DEFAULT_EXECD_PORT, config.use_server_proxy
                    )
                )
                origin = execd_endpoint.origin or origin
                if origin == SandboxOrigin.TEMPLATE:
                    logger.info(
                        "server reported origin=template for %s; routing "
                        "egress policy through the lifecycle control plane",
                        response.id,
                    )
                    egress_service = factory.create_network_policy_service(
                        response.id
                    )
                else:
                    egress_endpoint = await budget.endpoint(
                        lambda: sandbox_service.get_sandbox_endpoint(
                            response.id, DEFAULT_EGRESS_PORT, config.use_server_proxy
                        )
                    )
                    egress_service = factory.create_egress_service(egress_endpoint)
                created_services.append(egress_service)
            else:
                execd_endpoint, egress_endpoint = await _gather_fail_fast(
                    budget.endpoint(lambda: sandbox_service.get_sandbox_endpoint(
                        response.id, DEFAULT_EXECD_PORT, config.use_server_proxy
                    )),
                    budget.endpoint(lambda: sandbox_service.get_sandbox_endpoint(
                        response.id, DEFAULT_EGRESS_PORT, config.use_server_proxy
                    )),
                )
                origin = execd_endpoint.origin or origin
                if origin == SandboxOrigin.TEMPLATE:
                    logger.info(
                        "server reported origin=template for %s; routing "
                        "egress policy through the lifecycle control plane",
                        response.id,
                    )
                    egress_service = factory.create_network_policy_service(
                        response.id
                    )
                else:
                    egress_service = factory.create_egress_service(egress_endpoint)
                created_services.append(egress_service)

            sandbox = cls._assemble(
                sandbox_id=response.id,
                factory=factory,
                sandbox_service=sandbox_service,
                execd_endpoint=execd_endpoint,
                egress_service=egress_service,
                connection_config=config,
                custom_health_check=health_check,
                origin=origin,
                created_services=created_services,
            )

            if not skip_health_check:
                await sandbox._check_ready(budget)
                logger.info(f"Sandbox {sandbox.id} is ready")
            else:
                logger.info(
                    f"Sandbox {sandbox.id} created (skip_health_check=true, sandbox may not be ready yet)"
                )

            report_sandbox_create_metric(
                config,
                sandbox_id=sandbox.id,
                image=startup_source,
                create_duration_ms=int((time.monotonic() - create_started) * 1000),
                success=True,
            )

            return sandbox
        except BaseException as e:
            report_sandbox_create_metric(
                config,
                sandbox_id=sandbox_id,
                image=startup_source,
                create_duration_ms=int((time.monotonic() - create_started) * 1000),
                success=False,
            )
            try:
                if sandbox_id and sandbox_service:
                    try:
                        logger.warning(
                            f"Sandbox creation failed during initialization. Attempting to terminate zombie sandbox: {sandbox_id}"
                        )
                        await sandbox_service.kill_sandbox(sandbox_id)
                    except Exception as cleanup_ex:
                        logger.error(
                            f"Failed to clean up sandbox {sandbox_id} after creation failure",
                            exc_info=cleanup_ex,
                        )
            finally:
                await cls._cleanup_failed_init(
                    sandbox,
                    created_services,
                    config,
                    f"sandbox {sandbox_id or 'uninitialized'}",
                )
            if isinstance(e, asyncio.CancelledError):
                raise
            if isinstance(e, SandboxException):
                raise
            if not isinstance(e, Exception):
                raise
            logger.debug("Unexpected exception during sandbox creation", exc_info=e)
            raise SandboxInternalException(
                f"Internal exception when creating sandbox: {e}"
            ) from e

    @classmethod
    async def connect(
        cls,
        sandbox_id: str,
        connection_config: ConnectionConfig | None = None,
        health_check: Callable[["Sandbox"], Awaitable[bool]] | None = None,
        connect_timeout: timedelta = timedelta(seconds=30),
        health_check_polling_interval: timedelta = timedelta(milliseconds=200),
        skip_health_check: bool = False,
    ) -> "Sandbox":
        """
        Connect to an existing sandbox instance by ID.

        Args:
            sandbox_id: ID of the existing sandbox
            connection_config: Connection configuration
            health_check: Custom async health check function
            connect_timeout: Total budget for endpoint publication and health checks.
            health_check_polling_interval: Polling interval used while waiting for readiness/health.
            skip_health_check: Skip health checks; endpoint publication is still awaited.

        Returns:
            Connected Sandbox instance

        Raises:
            InvalidArgumentException: if required configuration is missing
            SandboxException: if sandbox connection fails
        """
        if not sandbox_id or not str(sandbox_id).strip():
            raise InvalidArgumentException("Sandbox ID must be specified")
        sandbox_id = str(sandbox_id)

        config = (connection_config or ConnectionConfig()).with_transport_if_missing()

        logger.info(f"Connecting to sandbox: {sandbox_id}")
        factory = AdapterFactory(config)
        sandbox: Sandbox | None = None
        created_services: list[object] = []

        try:
            sandbox_service = factory.create_sandbox_service()
            created_services.append(sandbox_service)
            budget = ReadinessBudget(connect_timeout, health_check_polling_interval)
            execd_endpoint = await budget.endpoint(lambda: sandbox_service.get_sandbox_endpoint(
                sandbox_id, DEFAULT_EXECD_PORT, config.use_server_proxy
            ))
            origin = execd_endpoint.origin or SandboxOrigin.UNKNOWN
            if origin == SandboxOrigin.TEMPLATE:
                # Template-backed (fsb) sandboxes have no sandbox-side egress
                # sidecar: policy operations go through the lifecycle control
                # plane, and the egress sidecar endpoint is never resolved.
                egress_service = factory.create_network_policy_service(sandbox_id)
            else:
                egress_endpoint = await budget.endpoint(lambda: sandbox_service.get_sandbox_endpoint(
                    sandbox_id, DEFAULT_EGRESS_PORT, config.use_server_proxy
                ))
                egress_service = factory.create_egress_service(egress_endpoint)
            created_services.append(egress_service)

            sandbox = cls._assemble(
                sandbox_id=sandbox_id,
                factory=factory,
                sandbox_service=sandbox_service,
                execd_endpoint=execd_endpoint,
                egress_service=egress_service,
                connection_config=config,
                custom_health_check=health_check,
                origin=origin,
                created_services=created_services,
            )

            if not skip_health_check:
                await sandbox._check_ready(budget)
            else:
                logger.info(
                    f"Connected to sandbox {sandbox_id} (skip_health_check=true, sandbox may not be ready yet)"
                )

            logger.info(f"Connected to sandbox {sandbox_id}")
            return sandbox
        except BaseException as e:
            await cls._cleanup_failed_init(
                sandbox, created_services, config, f"sandbox {sandbox_id}"
            )
            if not isinstance(e, Exception) or isinstance(e, SandboxException):
                raise
            logger.debug("Unexpected exception during sandbox connection", exc_info=e)
            raise SandboxInternalException(f"Failed to connect to sandbox: {e}") from e

    @classmethod
    async def resume(
        cls,
        sandbox_id: str,
        connection_config: ConnectionConfig | None = None,
        health_check: Callable[["Sandbox"], Awaitable[bool]] | None = None,
        resume_timeout: timedelta = timedelta(seconds=30),
        health_check_polling_interval: timedelta = timedelta(milliseconds=200),
        skip_health_check: bool = False,
        *,
        timeout: timedelta | None = None,
    ) -> "Sandbox":
        """
        Resume a paused sandbox by ID and return a new, usable Sandbox instance.

        This method performs the server-side resume operation, then re-resolves the execd endpoint
        (which may change across pause/resume on some backends), rebuilds service adapters, and
        optionally waits for readiness/health.

        Args:
            sandbox_id: ID of the paused sandbox to resume.
            connection_config: Connection configuration (shared transport, headers, timeouts).
            health_check: Optional custom async health check function (falls back to ping).
            timeout: Optional Fast Sandbox lifetime after resume, in whole seconds.
            resume_timeout: Total budget for endpoint publication and health checks after resuming.
            health_check_polling_interval: Polling interval used while waiting for readiness/health.
            skip_health_check: Skip health checks; endpoint publication is still awaited.
        """
        if not sandbox_id or not str(sandbox_id).strip():
            raise InvalidArgumentException("Sandbox ID must be specified")
        sandbox_id = str(sandbox_id)
        validate_polling_interval(health_check_polling_interval)

        config = (connection_config or ConnectionConfig()).with_transport_if_missing()

        logger.info(f"Resuming sandbox: {sandbox_id}")
        factory = AdapterFactory(config)
        sandbox: Sandbox | None = None
        created_services: list[object] = []

        try:
            sandbox_service = factory.create_sandbox_service()
            created_services.append(sandbox_service)
            if timeout is None:
                await sandbox_service.resume_sandbox(sandbox_id)
            else:
                await sandbox_service.resume_sandbox(sandbox_id, timeout=timeout)

            budget = ReadinessBudget(resume_timeout, health_check_polling_interval)
            execd_endpoint = await budget.endpoint(lambda: sandbox_service.get_sandbox_endpoint(
                sandbox_id, DEFAULT_EXECD_PORT, config.use_server_proxy
            ))
            origin = execd_endpoint.origin or SandboxOrigin.UNKNOWN
            if origin == SandboxOrigin.TEMPLATE:
                # Template-backed (fsb) sandboxes have no sandbox-side egress
                # sidecar: policy operations go through the lifecycle control
                # plane, and the egress sidecar endpoint is never resolved.
                egress_service = factory.create_network_policy_service(sandbox_id)
            else:
                egress_endpoint = await budget.endpoint(lambda: sandbox_service.get_sandbox_endpoint(
                    sandbox_id, DEFAULT_EGRESS_PORT, config.use_server_proxy
                ))
                egress_service = factory.create_egress_service(egress_endpoint)
            created_services.append(egress_service)

            sandbox = cls._assemble(
                sandbox_id=sandbox_id,
                factory=factory,
                sandbox_service=sandbox_service,
                execd_endpoint=execd_endpoint,
                egress_service=egress_service,
                connection_config=config,
                custom_health_check=health_check,
                origin=origin,
                created_services=created_services,
            )

            if not skip_health_check:
                await sandbox._check_ready(budget)
            else:
                logger.info(
                    f"Resumed sandbox {sandbox_id} (skip_health_check=true, sandbox may not be ready yet)"
                )

            return sandbox
        except BaseException as e:
            await cls._cleanup_failed_init(
                sandbox, created_services, config, f"sandbox {sandbox_id}"
            )
            if not isinstance(e, Exception) or isinstance(e, SandboxException):
                raise
            logger.debug("Unexpected exception during sandbox resume", exc_info=e)
            raise SandboxInternalException(f"Failed to resume sandbox: {e}") from e

    async def __aenter__(self) -> "Sandbox":
        """Async context manager entry."""
        return self

    async def __aexit__(self, exc_type: Any, exc_val: Any, exc_tb: Any) -> None:
        """Async context manager exit."""
        await self.close()


@dataclass(frozen=True)
class SandboxFork:
    """Ordered outcomes of one fork and the snapshot shared by its branches."""

    snapshot_id: str
    results: tuple[Sandbox | SandboxException, ...]
    _config: ConnectionConfig = field(repr=False)

    def __iter__(self) -> Iterator[Sandbox | SandboxException]:
        return iter(self.results)

    async def destroy(self) -> None:
        """Terminate all successful branches before deleting their shared snapshot."""
        async with await SandboxManager.create(connection_config=self._config) as manager:

            async def remove(branch: Sandbox) -> None:
                try:
                    with ignore_not_found():
                        await manager.kill_sandbox(branch.id)
                finally:
                    await branch.close()

            # Attempt every branch even if one fails. A failed kill can be retried
            # with this manager API after the branch's own clients are closed.
            async with AsyncExitStack() as cleanup:
                for branch in self.results:
                    if isinstance(branch, Sandbox):
                        cleanup.push_async_callback(remove, branch)
            with snapshot_delete_budget(
                self.snapshot_id, self._config.request_timeout
            ) as budget:
                while True:
                    try:
                        await budget.run(
                            lambda: manager.delete_snapshot(self.snapshot_id)
                        )
                        return
                    except SandboxApiException as error:
                        if not is_snapshot_delete_conflict(error):
                            raise
                        budget.last_error = error
                    await asyncio.sleep(min(budget.interval, budget.remaining()))
