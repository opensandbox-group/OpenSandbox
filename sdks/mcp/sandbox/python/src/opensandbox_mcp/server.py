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

from __future__ import annotations

import asyncio
import codecs
import contextlib
import functools
from collections.abc import AsyncIterator
from contextlib import asynccontextmanager
from dataclasses import dataclass, field
from datetime import timedelta
from typing import Literal

from mcp.server.mcpserver import Context, MCPServer
from mcp.server.mcpserver.exceptions import ToolError
from opensandbox import Sandbox, SandboxManager
from opensandbox.config import ConnectionConfig
from opensandbox.exceptions import SandboxError, SandboxException
from opensandbox.models.execd import (
    CommandLogs,
    CommandStatus,
    Execution,
    RunCommandOpts,
)
from opensandbox.models.filesystem import (
    ContentReplaceEntry,
    ContentReplaceResult,
    EntryInfo,
    MoveEntry,
    SearchEntry,
    WriteEntry,
)
from opensandbox.models.sandboxes import (
    NetworkPolicy,
    PagedSandboxInfos,
    PagedSnapshotInfos,
    SandboxEndpoint,
    SandboxFilter,
    SandboxImageAuth,
    SandboxImageSpec,
    SandboxInfo,
    SandboxMetrics,
    SandboxRenewResponse,
    SnapshotFilter,
    SnapshotInfo,
)
from opensandbox.models.templates import (
    PagedTemplateInfos,
    TemplateFilter,
    TemplateInfo,
)
from pydantic import BaseModel, Field


@dataclass
class ServerState:
    sandboxes: dict[str, Sandbox] = field(default_factory=dict)
    connection_config: ConnectionConfig = field(default_factory=ConnectionConfig)
    lock: asyncio.Lock = field(default_factory=asyncio.Lock)
    connecting: dict[str, asyncio.Task[Sandbox | Exception]] = field(
        default_factory=dict
    )
    kill_epochs: dict[str, int] = field(default_factory=dict)
    # What advanced kill_epochs last, for the error an interrupted connect reports.
    epoch_reasons: dict[str, str] = field(default_factory=dict)

    async def add(self, sandbox: Sandbox) -> None:
        async with self.lock:
            old = self.sandboxes.get(sandbox.id)
            self.sandboxes[sandbox.id] = sandbox
        if old is not None and old is not sandbox:
            await old.close()

    async def get(self, sandbox_id: str) -> Sandbox | None:
        async with self.lock:
            return self.sandboxes.get(sandbox_id)

    async def remove(self, sandbox_id: str) -> Sandbox | None:
        async with self.lock:
            return self.sandboxes.pop(sandbox_id, None)

    async def aclose(self) -> None:
        async with self.lock:
            sandboxes = list(self.sandboxes.values())
            self.sandboxes.clear()
        for sandbox in sandboxes:
            with contextlib.suppress(Exception):
                await sandbox.close()
        await self.connection_config.close_transport_if_owned()


def _discard_connecting(
    state: ServerState, sandbox_id: str, task: asyncio.Task[Sandbox | Exception]
) -> None:
    # Only pop if this task is still the mapped entry (a stale callback
    # must not evict a newer connect).
    if state.connecting.get(sandbox_id) is task:
        state.connecting.pop(sandbox_id)


def _connect_interrupted_error(state: ServerState, sandbox_id: str) -> ToolError:
    reason = state.epoch_reasons.get(sandbox_id, "killed")
    return ToolError(f"Sandbox {sandbox_id} was {reason} while connection was in progress")


class StatusResponse(BaseModel):
    status: str = Field(description="Operation status string.")

class DirectoryEntryInput(BaseModel):
    path: str = Field(description="Directory path.")
    mode: int = Field(default=755, description="Unix permissions for the directory.")
    owner: str | None = Field(default=None, description="Owner name or decimal UID string on Unix.")
    group: str | None = Field(default=None, description="Group name or decimal GID string on Unix.")

class SandboxInfoResponse(BaseModel):
    sandbox_id: str = Field(description="Sandbox identifier.")
    info: SandboxInfo = Field(description="Sandbox info payload.")

class SandboxHealthResponse(BaseModel):
    sandbox_id: str = Field(description="Sandbox identifier.")
    healthy: bool = Field(description="Sandbox health status.")

class FileReadResponse(BaseModel):
    path: str = Field(description="File path.")
    content: str = Field(description="File content.")


def _borrowed_config(state: ServerState) -> ConnectionConfig:
    """Borrow the shared transport so per-call cleanup cannot close other sandboxes' connections."""
    config = state.connection_config.model_copy()
    config._owns_transport = False
    return config


def register_tools(
    mcp: MCPServer,
    *,
    prefix: str = "",
    state: ServerState | None = None,
    connection_config: ConnectionConfig | None = None,
) -> ServerState:
    """Register sandbox tools on an MCP server instance."""
    config = (connection_config or ConnectionConfig()).with_transport_if_missing()
    state = state or ServerState(connection_config=config)
    name_prefix = f"{prefix}_" if prefix else ""

    def tool():
        def decorator(func):
            if name_prefix:
                func.__name__ = f"{name_prefix}{func.__name__}"

            # MCP 2.x reports any exception other than ToolError as a bare
            # "Error executing tool"; SDK errors (not found, auth, ...) are
            # expected outcomes the client needs to see.
            @functools.wraps(func)
            async def wrapper(*args, **kwargs):
                try:
                    return await func(*args, **kwargs)
                except (SandboxException, ValueError, OverflowError) as exc:
                    raise ToolError(str(exc)) from exc

            return mcp.tool()(wrapper)

        return decorator

    async def _connect_and_register(
        sandbox_id: str, expected_epoch: int
    ) -> Sandbox | Exception:
        # A failure is returned, not raised: once every caller is cancelled,
        # asyncio.shield (Python 3.14+) reports a failed task to the loop
        # exception handler, although nobody waits for it any more.
        try:
            sandbox = await Sandbox.connect(
                sandbox_id, connection_config=_borrowed_config(state)
            )
        except Exception as exc:
            return exc
        old: Sandbox | None = None
        interrupted_while_connecting = False
        async with state.lock:
            if state.kill_epochs.get(sandbox_id, 0) != expected_epoch:
                interrupted_while_connecting = True
            else:
                old = state.sandboxes.get(sandbox.id)
                state.sandboxes[sandbox.id] = sandbox
        if interrupted_while_connecting:
            await sandbox.close()
            return _connect_interrupted_error(state, sandbox_id)
        if old is not None and old is not sandbox:
            await old.close()
        return sandbox

    async def _get_or_connect_sandbox(
        sandbox_id: str,
        *,
        connect_if_missing: bool,
    ) -> Sandbox:
        # Lock held only for lookup + in-flight dedup; the connect itself
        # runs outside the lock so a slow connect can't stall unrelated
        # tool calls. Same-id connects still coalesce onto one task.
        async with state.lock:
            sandbox = state.sandboxes.get(sandbox_id)
            if sandbox is not None:
                return sandbox
            task = state.connecting.get(sandbox_id)
            if task is None:
                if not connect_if_missing:
                    raise ToolError(
                        "Sandbox not found in local registry. Call sandbox_connect or "
                        "set connect_if_missing=True with connection parameters."
                    )
                epoch = state.kill_epochs.get(sandbox_id, 0)
                task = asyncio.ensure_future(
                    _connect_and_register(sandbox_id, epoch)
                )
                state.connecting[sandbox_id] = task
                task.add_done_callback(
                    lambda t: _discard_connecting(state, sandbox_id, t)
                )
        # Other tool calls may be waiting on the same task, so cancelling this
        # call (e.g. the client cancelled the request) must not cancel it.
        result = await asyncio.shield(task)
        if isinstance(result, Exception):
            raise result
        return result

    async def _validate_and_register(
        sandbox: Sandbox, sandbox_id: str, expected_epoch: int
    ) -> SandboxInfoResponse:
        """Validate a handle obtained for sandbox_id, then register it.

        Every await is followed by a look at the kill epoch: a sandbox_kill
        or sandbox_pause that ran meanwhile must not end with the sandbox
        registered again.
        """
        # Check 1 (before validation): a sandbox killed or paused while its
        # handle was being obtained must not issue get_info() through the
        # handle or touch the registry.
        async with state.lock:
            killed = state.kill_epochs.get(sandbox_id, 0) != expected_epoch
        if killed:
            with contextlib.suppress(Exception):
                await sandbox.close()
            raise _connect_interrupted_error(state, sandbox_id)
        # Validate the new handle before it replaces, and closes, a previously
        # registered one: a failed get_info() must leave the existing entry
        # usable instead of emptying the registry.
        try:
            info = await sandbox.get_info()
        except BaseException as exc:
            with contextlib.suppress(Exception):
                await sandbox.close()
            # Check 2: a kill or pause can make get_info() itself fail; it
            # still deserves the interrupted error rather than the API failure.
            async with state.lock:
                killed = state.kill_epochs.get(sandbox_id, 0) != expected_epoch
            if killed:
                raise _connect_interrupted_error(state, sandbox_id) from exc
            raise
        # Check 3: a kill or pause between validation and registration. One
        # after registration is covered by sandbox_kill and sandbox_pause
        # popping the entry.
        old: Sandbox | None = None
        async with state.lock:
            killed = state.kill_epochs.get(sandbox_id, 0) != expected_epoch
            if not killed:
                old = state.sandboxes.get(sandbox.id)
                state.sandboxes[sandbox.id] = sandbox
        if killed:
            with contextlib.suppress(Exception):
                await sandbox.close()
            raise _connect_interrupted_error(state, sandbox_id)
        if old is not None and old is not sandbox:
            with contextlib.suppress(Exception):
                await old.close()
        return SandboxInfoResponse(sandbox_id=sandbox.id, info=info)

    @tool()
    async def sandbox_create(
        image: str | None = None,
        ctx: Context[None, None] | None = None,
        *,
        template_id: str | None = None,
        snapshot_id: str | None = None,
        auth_username: str | None = None,
        auth_password: str | None = None,
        timeout_seconds: float = 600,
        ready_timeout_seconds: float = 30,
        health_check_polling_interval_ms: int = 200,
        skip_health_check: bool = False,
        env: dict[str, str] | None = None,
        metadata: dict[str, str] | None = None,
        resource: dict[str, str] | None = None,
        network_policy: NetworkPolicy | None = None,
        extensions: dict[str, str] | None = None,
        entrypoint: list[str] | None = None,
    ) -> SandboxInfoResponse:
        """Create a sandbox and store it in the MCP server session.

        Provide exactly one of image, template_id, or snapshot_id. The MCP
        server tracks the new sandbox locally for subsequent tool calls.

        Parameters:
            image: Container image reference (e.g., "python:3.11").
            ctx: MCP context for progress reporting (optional).
            template_id: Existing Fast Sandbox template ID in Succeeded state.
            snapshot_id: Existing snapshot ID to restore.
            auth_username: Registry username. Requires image and auth_password.
            auth_password: Registry password/token. Requires image and auth_username.
            timeout_seconds: Sandbox lifetime in seconds (absolute TTL).
            ready_timeout_seconds: Max time to wait for readiness checks.
            health_check_polling_interval_ms: Interval between health checks in ms.
            skip_health_check: If True, return before readiness checks complete.
            env: Environment variables for image or snapshot creation. The
                minimum supported Python SDK lacks template env overrides.
            metadata: Custom metadata for the sandbox (string map).
            resource: Resource limits (cpu/memory/etc.) as string map. Templates
                define their own limits. For snapshot restores, provide limits if
                the backend requires them. Omit resource or pass an empty map
                to inherit the recorded limits on supported restores.
            network_policy: Optional egress network policy (NetworkPolicy model).
                Example: NetworkPolicy(
                    default_action="deny",
                    egress=[{"action": "allow", "target": "pypi.org"}],
                )
            extensions: Opaque extension parameters passed through to the server.
            entrypoint: Entrypoint command list for image-based creation.

        Returns:
            SandboxInfoResponse with:
                sandbox_id: The new sandbox identifier.
                info: Sandbox info payload from the SDK.

        Raises:
            ToolError: If the source or its options are invalid.
            Exception: If sandbox creation fails.

        Example:
            result = await sandbox_create(
                image="python:3.11",
                env={"PYTHONPATH": "/app"},
                resource={"cpu": "1", "memory": "2Gi"},
            )
        """
        if ctx:
            await ctx.report_progress(progress=0.1, total=1.0, message="Validating input")
        if sum(source is not None for source in (image, template_id, snapshot_id)) != 1:
            raise ToolError("Provide exactly one of image, template_id, or snapshot_id")
        if image is not None and not image.strip():
            raise ToolError("image cannot be blank")
        if image is None:
            if auth_username or auth_password:
                raise ToolError("auth_username and auth_password require image")
            if entrypoint:
                raise ToolError("entrypoint requires image")
        if template_id is not None:
            template_id = template_id.strip()
            if not template_id:
                raise ToolError("template_id cannot be blank")
            if resource:
                raise ToolError("resource cannot be provided with template_id")
            if env:
                raise ToolError(
                    "env cannot be provided with template_id in MCP because Python SDK "
                    "1.3.1 lacks template env support. Use a Python SDK with template env "
                    "support and enable runtime-init to set template environment variables."
                )
        elif snapshot_id is not None:
            snapshot_id = snapshot_id.strip()
            if not snapshot_id:
                raise ToolError("snapshot_id cannot be blank")
            resource = resource or None
        image_auth = None
        if auth_username or auth_password:
            if not auth_username or not auth_password:
                raise ToolError(
                    "auth_username and auth_password must be provided together"
                )
            image_auth = SandboxImageAuth(
                username=auth_username,
                password=auth_password,
            )
        image_spec = (
            SandboxImageSpec(image=image, auth=image_auth) if image is not None else None
        )
        if ctx:
            await ctx.report_progress(
                progress=0.3, total=1.0, message="Creating sandbox"
            )
        timeout = timedelta(seconds=timeout_seconds)
        ready_timeout = timedelta(seconds=ready_timeout_seconds)
        polling_interval = timedelta(milliseconds=health_check_polling_interval_ms)
        connection_config = _borrowed_config(state)
        if template_id is not None:
            sandbox = await Sandbox.create_from_template(
                template_id,
                timeout=timeout,
                ready_timeout=ready_timeout,
                metadata=metadata,
                network_policy=network_policy,
                extensions=extensions,
                health_check_polling_interval=polling_interval,
                skip_health_check=skip_health_check,
                connection_config=connection_config,
            )
        else:
            sandbox = await Sandbox.create(
                image_spec,
                snapshot_id=snapshot_id,
                inherit_snapshot_resources=snapshot_id is not None and resource is None,
                timeout=timeout,
                ready_timeout=ready_timeout,
                env=env,
                metadata=metadata,
                resource=resource,
                network_policy=network_policy,
                extensions=extensions,
                entrypoint=entrypoint if image is not None else None,
                health_check_polling_interval=polling_interval,
                skip_health_check=skip_health_check,
                connection_config=connection_config,
            )
        await state.add(sandbox)
        try:
            if ctx:
                await ctx.report_progress(
                    progress=0.8, total=1.0, message="Fetching sandbox info"
                )
            info = await sandbox.get_info()
            if ctx:
                await ctx.report_progress(progress=1.0, total=1.0, message="Done")
        except BaseException:
            removed = await state.remove(sandbox.id)
            target = removed or sandbox
            try:
                await target.kill()
            finally:
                with contextlib.suppress(Exception):
                    await target.close()
            raise
        return SandboxInfoResponse(sandbox_id=sandbox.id, info=info)

    @tool()
    async def sandbox_connect(
        sandbox_id: str,
        *,
        connect_timeout_seconds: float = 30,
        health_check_polling_interval_ms: int = 200,
        skip_health_check: bool = False,
    ) -> SandboxInfoResponse:
        """Connect to an existing sandbox and store it locally.

        Use this when a sandbox already exists and you want to use it in this
        MCP server session without creating a new one.

        Parameters:
            sandbox_id: Existing sandbox identifier.
            connect_timeout_seconds: Max time to wait for readiness.
            health_check_polling_interval_ms: Interval between health checks in ms.
            skip_health_check: If True, return before readiness checks complete.

        Returns:
            SandboxInfoResponse with:
                sandbox_id: The sandbox identifier.
                info: Sandbox info payload from the SDK.

        Example:
            result = await sandbox_connect(sandbox_id="sbx_123")
        """
        async with state.lock:
            expected_epoch = state.kill_epochs.get(sandbox_id, 0)
        sandbox = await Sandbox.connect(
            sandbox_id,
            connection_config=_borrowed_config(state),
            connect_timeout=timedelta(seconds=connect_timeout_seconds),
            health_check_polling_interval=timedelta(
                milliseconds=health_check_polling_interval_ms
            ),
            skip_health_check=skip_health_check,
        )
        return await _validate_and_register(sandbox, sandbox_id, expected_epoch)

    @tool()
    async def sandbox_pause(
        sandbox_id: str,
    ) -> StatusResponse:
        """Pause a running sandbox and forget its local handle.

        The sandbox keeps its state but stops running; call sandbox_resume to
        use it again. Whether a sandbox can be paused is left to the server.

        Parameters:
            sandbox_id: Target sandbox identifier.

        Returns:
            {"status": "paused"} when successful.

        Example:
            result = await sandbox_pause(sandbox_id="sbx_123")
        """
        sandbox = await state.get(sandbox_id)
        if sandbox is None:
            manager = await SandboxManager.create(
                connection_config=_borrowed_config(state)
            )
            try:
                await manager.pause_sandbox(sandbox_id)
            finally:
                await manager.close()
        else:
            await sandbox.pause()
        # A paused sandbox has no reachable endpoint, so its handle is not
        # kept. Advancing the epoch also fences out connections that started
        # before the pause: left alone, one would register a handle to the
        # endpoint that just went away.
        async with state.lock:
            state.kill_epochs[sandbox_id] = state.kill_epochs.get(sandbox_id, 0) + 1
            state.epoch_reasons[sandbox_id] = "paused"
            state.connecting.pop(sandbox_id, None)
            paused = state.sandboxes.pop(sandbox_id, None)
        if paused is not None:
            with contextlib.suppress(Exception):
                await paused.close()
        return StatusResponse(status="paused")

    @tool()
    async def sandbox_resume(
        sandbox_id: str,
    ) -> SandboxInfoResponse:
        """Resume a paused sandbox and register it in this session.

        Waits until the sandbox is ready, so its sandbox_id can be used with
        the other tools right away. A sandbox already registered under the
        same ID is replaced.

        Parameters:
            sandbox_id: Paused sandbox identifier.

        Returns:
            SandboxInfoResponse with:
                sandbox_id: The sandbox identifier.
                info: Sandbox info payload from the SDK.

        Example:
            result = await sandbox_resume(sandbox_id="sbx_123")
        """
        async with state.lock:
            expected_epoch = state.kill_epochs.get(sandbox_id, 0)
        sandbox = await Sandbox.resume(
            sandbox_id,
            connection_config=_borrowed_config(state),
        )
        return await _validate_and_register(sandbox, sandbox_id, expected_epoch)

    @tool()
    async def sandbox_kill(
        sandbox_id: str,
    ) -> StatusResponse:
        """Terminate a sandbox by ID and remove it from local registry.

        Parameters:
            sandbox_id: Target sandbox identifier.

        Returns:
            {"status": "killed"} when successful.
        """
        async with state.lock:
            state.kill_epochs[sandbox_id] = state.kill_epochs.get(sandbox_id, 0) + 1
            state.epoch_reasons[sandbox_id] = "killed"
            state.connecting.pop(sandbox_id, None)
            sandbox = state.sandboxes.pop(sandbox_id, None)
        if sandbox is None:
            manager = await SandboxManager.create(
                connection_config=_borrowed_config(state)
            )
            try:
                await manager.kill_sandbox(sandbox_id)
            finally:
                await manager.close()
        else:
            try:
                await sandbox.kill()
            finally:
                await sandbox.close()
        return StatusResponse(status="killed")

    @tool()
    async def sandbox_get_info(
        sandbox_id: str,
    ) -> SandboxInfo:
        """Fetch sandbox info by ID.

        Parameters:
            sandbox_id: Target sandbox identifier.

        Returns:
            Sandbox info dict from the SDK.
        """
        sandbox = await state.get(sandbox_id)
        if sandbox is not None:
            return await sandbox.get_info()
        manager = await SandboxManager.create(
            connection_config=_borrowed_config(state)
        )
        try:
            info = await manager.get_sandbox_info(sandbox_id)
        finally:
            await manager.close()
        return info

    @tool()
    async def sandbox_list(
        ctx: Context[None, None] | None = None,
        *,
        filter: SandboxFilter | None = None,
    ) -> PagedSandboxInfos:
        """List sandboxes matching filter criteria.

        Parameters:
            ctx: MCP context for progress reporting (optional).
            filter: SandboxFilter object (states, metadata, page, page_size).

        Returns:
            Paginated sandbox list.
        """
        if ctx:
            await ctx.report_progress(progress=0.1, total=1.0, message="Listing sandboxes")
        filter = filter or SandboxFilter()
        manager = await SandboxManager.create(
            connection_config=_borrowed_config(state)
        )
        try:
            result = await manager.list_sandbox_infos(filter)
        finally:
            await manager.close()
        if ctx:
            await ctx.report_progress(progress=1.0, total=1.0, message="Done")
        return result

    @tool()
    async def sandbox_renew(
        sandbox_id: str,
        *,
        timeout_seconds: float,
    ) -> SandboxRenewResponse:
        """Set the sandbox to expire timeout_seconds from now.

        This replaces the current expiration time instead of adding to it, so a
        value smaller than the remaining lifetime shortens the sandbox's life.
        Call sandbox_get_info first and compare expires_at if you only want to
        extend it.

        Parameters:
            sandbox_id: Target sandbox identifier.
            timeout_seconds: Seconds from now until the sandbox expires.

        Returns:
            Renew response dict including new expiration time.
        """
        sandbox = await state.get(sandbox_id)
        if sandbox is None:
            manager = await SandboxManager.create(
                connection_config=_borrowed_config(state)
            )
            try:
                response = await manager.renew_sandbox(
                    sandbox_id, timedelta(seconds=timeout_seconds)
                )
            finally:
                await manager.close()
        else:
            response = await sandbox.renew(timedelta(seconds=timeout_seconds))
        return response

    @tool()
    async def sandbox_get_metrics(
        sandbox_id: str,
        *,
        connect_if_missing: bool = False,
    ) -> SandboxMetrics:
        """Get resource metrics for a sandbox.

        Parameters:
            sandbox_id: Target sandbox identifier.
            connect_if_missing: Connect if sandbox not in local registry.

        Returns:
            Metrics dict.
        """
        sandbox = await _get_or_connect_sandbox(
            sandbox_id,
            connect_if_missing=connect_if_missing,
        )
        metrics = await sandbox.get_metrics()
        return metrics

    @tool()
    async def sandbox_healthcheck(
        sandbox_id: str,
        *,
        connect_if_missing: bool = False,
    ) -> SandboxHealthResponse:
        """Check if a sandbox is healthy.

        Parameters:
            sandbox_id: Target sandbox identifier.
            connect_if_missing: Connect if sandbox not in local registry.

        Returns:
            {"sandbox_id": "...", "healthy": true|false}.
        """
        sandbox = await _get_or_connect_sandbox(
            sandbox_id,
            connect_if_missing=connect_if_missing,
        )
        healthy = await sandbox.is_healthy()
        return SandboxHealthResponse(sandbox_id=sandbox_id, healthy=healthy)

    @tool()
    async def command_run(
        sandbox_id: str,
        command: str,
        *,
        background: bool = False,
        working_directory: str | None = None,
        timeout_seconds: float | None = None,
        connect_if_missing: bool = False,
    ) -> Execution:
        """Run a command inside a sandbox.
        Parameters:
            sandbox_id: Target sandbox identifier.
            command: Shell command to execute (supports pipes/redirects).
            background: If True, run asynchronously and return immediately.
            working_directory: Working directory for the command.
            timeout_seconds: Maximum run time in seconds (at least 0.001); the
                server terminates the command when it is reached. Omit for no limit.
            connect_if_missing: Connect if sandbox not in local registry.

        Returns:
            Execution result with id, exit code, and streamed logs; timing
            lives on the ``complete`` event (``execution_time_in_millis``).

        Example:
            result = await command_run("sbx_123", "ls -la", working_directory="/")
        """
        # execd counts the timeout in whole milliseconds and treats 0 as no limit.
        if timeout_seconds is not None and not timeout_seconds >= 0.001:
            raise ToolError("timeout_seconds must be at least 0.001")
        sandbox = await _get_or_connect_sandbox(
            sandbox_id,
            connect_if_missing=connect_if_missing,
        )
        opts = RunCommandOpts(
            background=background,
            working_directory=working_directory,
            timeout=(
                timedelta(seconds=timeout_seconds)
                if timeout_seconds is not None
                else None
            ),
        )
        execution = await sandbox.commands.run(command, opts=opts)
        return execution

    @tool()
    async def command_interrupt(
        sandbox_id: str,
        execution_id: str,
        *,
        connect_if_missing: bool = False,
    ) -> StatusResponse:
        """Interrupt a running command execution.

        Parameters:
            sandbox_id: Target sandbox identifier.
            execution_id: Execution identifier to interrupt.
            connect_if_missing: Connect if sandbox not in local registry.

        Returns:
            {"status": "interrupted"} when successful.
        """
        sandbox = await _get_or_connect_sandbox(
            sandbox_id,
            connect_if_missing=connect_if_missing,
        )
        await sandbox.commands.interrupt(execution_id)
        return StatusResponse(status="interrupted")

    @tool()
    async def command_get_status(
        sandbox_id: str,
        execution_id: str,
        *,
        connect_if_missing: bool = False,
    ) -> CommandStatus:
        """Get the status of a command started by command_run.

        Works for both foreground and background executions.

        Parameters:
            sandbox_id: Target sandbox identifier.
            execution_id: Execution identifier returned by command_run.
            connect_if_missing: Connect if sandbox not in local registry.

        Returns:
            Command status with running flag, exit code, error, and
            start/finish timestamps. ``running=False`` means the command has
            finished; check ``exit_code`` and ``error`` for the outcome.
            ``running=None`` means the state is unknown, not that the command
            failed. Completed command records are retained for at least 24
            hours, so a "not found" error can mean the record expired.

        Example:
            status = await command_get_status("sbx_123", "cmd_abc")
        """
        sandbox = await _get_or_connect_sandbox(
            sandbox_id,
            connect_if_missing=connect_if_missing,
        )
        return await sandbox.commands.get_command_status(execution_id)

    @tool()
    async def command_get_logs(
        sandbox_id: str,
        execution_id: str,
        *,
        cursor: int | None = None,
        connect_if_missing: bool = False,
    ) -> CommandLogs:
        """Read the combined stdout/stderr of a background command.

        Pass the returned ``cursor`` back on the next call to read only new
        output; omit it to read from the start of the log. Treat ``cursor``
        as an opaque server-side position and never derive it from the
        content length.
        Empty ``content`` does not mean the command finished; use
        command_get_status for that. Each read returns at most one page of
        16 MiB, so once command_get_status reports ``running=False``, keep
        calling this tool with the last cursor until ``content`` is empty and
        ``cursor`` stops advancing to drain the remaining output.

        Parameters:
            sandbox_id: Target sandbox identifier.
            execution_id: Execution identifier returned by command_run with
                background=True.
            cursor: Cursor returned by a previous call; omit to read from the
                start of the log.
            connect_if_missing: Connect if sandbox not in local registry.

        Returns:
            Command logs with ``content`` (stdout and stderr combined) and the
            ``cursor`` for the next incremental read. ``cursor`` is null when
            the server does not report one; keep the previous cursor then.

        Example:
            logs = await command_get_logs("sbx_123", "cmd_abc", cursor=128)
        """
        sandbox = await _get_or_connect_sandbox(
            sandbox_id,
            connect_if_missing=connect_if_missing,
        )
        return await sandbox.commands.get_background_command_logs(
            execution_id, cursor=cursor
        )

    @tool()
    async def file_read(
        sandbox_id: str,
        path: str,
        *,
        encoding: str = "utf-8",
        range_header: str | None = None,
        connect_if_missing: bool = False,
    ) -> FileReadResponse:
        """Read a text file from the sandbox.

        Parameters:
            sandbox_id: Target sandbox identifier.
            path: File path to read.
            encoding: Text encoding.
            range_header: Optional byte range header (e.g., "bytes=0-1023").
            connect_if_missing: Connect if sandbox not in local registry.

        Returns:
            {"path": "...", "content": "..."}.

        """
        # Match what the SDK does with this value: it decodes the response
        # body with bytes.decode(encoding) (see
        # sdks/sandbox/python/src/opensandbox/adapters/filesystem_adapter.py:216-217),
        # which raises LookupError both for an unknown codec and for non-text
        # codecs such as "hex" or "base64" (codecs.lookup() accepts those).
        # The tool wrapper does not map LookupError to ToolError, so reject
        # unsupported encodings here, before contacting the sandbox.
        try:
            codec = codecs.lookup(encoding)
        except LookupError as exc:
            raise ToolError(f"Unsupported text encoding: {encoding!r}") from exc
        if not getattr(codec, "_is_text_encoding", True):
            raise ToolError(f"Unsupported text encoding: {encoding!r}")
        sandbox = await _get_or_connect_sandbox(
            sandbox_id,
            connect_if_missing=connect_if_missing,
        )
        content = await sandbox.files.read_file(
            path, encoding=encoding, range_header=range_header
        )
        return FileReadResponse(path=path, content=content)

    @tool()
    async def file_write(
        sandbox_id: str,
        path: str,
        content: str,
        *,
        encoding: str = "utf-8",
        mode: int = 755,
        owner: str | None = None,
        group: str | None = None,
        connect_if_missing: bool = False,
    ) -> StatusResponse:
        """Write a text file inside the sandbox.

        Parameters:
            sandbox_id: Target sandbox identifier.
            path: Destination file path.
            content: File content.
            encoding: Text encoding.
            mode: Unix file permissions.
            owner: Owner name or decimal UID string on Unix.
            group: Group name or decimal GID string on Unix.
            connect_if_missing: Connect if sandbox not in local registry.

        Returns:
            {"status": "written"} when successful.
        """
        sandbox = await _get_or_connect_sandbox(
            sandbox_id,
            connect_if_missing=connect_if_missing,
        )
        await sandbox.files.write_file(
            path,
            content,
            encoding=encoding,
            mode=mode,
            owner=owner,
            group=group,
        )
        return StatusResponse(status="written")

    @tool()
    async def file_delete(
        sandbox_id: str,
        paths: list[str],
        *,
        connect_if_missing: bool = False,
    ) -> StatusResponse:
        """Delete files inside the sandbox.

        Parameters:
            sandbox_id: Target sandbox identifier.
            paths: File paths to delete.
            connect_if_missing: Connect if sandbox not in local registry.

        Returns:
            {"status": "deleted"} when successful.
        """
        sandbox = await _get_or_connect_sandbox(
            sandbox_id,
            connect_if_missing=connect_if_missing,
        )
        await sandbox.files.delete_files(paths)
        return StatusResponse(status="deleted")

    @tool()
    async def file_search(
        sandbox_id: str,
        path: str,
        pattern: str,
        *,
        connect_if_missing: bool = False,
    ) -> list[EntryInfo]:
        """Search for files matching a pattern.

        Parameters:
            sandbox_id: Target sandbox identifier.
            path: Base directory to search.
            pattern: Glob pattern (e.g., "*.py").
            connect_if_missing: Connect if sandbox not in local registry.

        Returns:
            List of entry info objects.
        """
        sandbox = await _get_or_connect_sandbox(
            sandbox_id,
            connect_if_missing=connect_if_missing,
        )
        results = await sandbox.files.search(SearchEntry(path=path, pattern=pattern))
        return results

    @tool()
    async def file_create_directories(
        sandbox_id: str,
        entries: list[DirectoryEntryInput],
        *,
        connect_if_missing: bool = False,
    ) -> StatusResponse:
        """Create directories inside the sandbox.

        Parameters:
            sandbox_id: Target sandbox identifier.
            entries: List of directory entries (path, mode, owner, group).
            connect_if_missing: Connect if sandbox not in local registry.

        Returns:
            {"status": "created"} when successful.
        """
        sandbox = await _get_or_connect_sandbox(
            sandbox_id,
            connect_if_missing=connect_if_missing,
        )
        write_entries = [
            WriteEntry(**entry.model_dump(exclude_none=True)) for entry in entries
        ]
        await sandbox.files.create_directories(write_entries)
        return StatusResponse(status="created")

    @tool()
    async def file_delete_directories(
        sandbox_id: str,
        paths: list[str],
        *,
        connect_if_missing: bool = False,
    ) -> StatusResponse:
        """Delete directories inside the sandbox.

        Parameters:
            sandbox_id: Target sandbox identifier.
            paths: Directory paths to delete.
            connect_if_missing: Connect if sandbox not in local registry.

        Returns:
            {"status": "deleted"} when successful.
        """
        sandbox = await _get_or_connect_sandbox(
            sandbox_id,
            connect_if_missing=connect_if_missing,
        )
        await sandbox.files.delete_directories(paths)
        return StatusResponse(status="deleted")

    @tool()
    async def file_move(
        sandbox_id: str,
        entries: list[MoveEntry],
        *,
        connect_if_missing: bool = False,
    ) -> StatusResponse:
        """Move or rename files/directories inside the sandbox.

        Parameters:
            sandbox_id: Target sandbox identifier.
            entries: List of move entries (source, destination).
            connect_if_missing: Connect if sandbox not in local registry.

        Returns:
            {"status": "moved"} when successful.
        """
        sandbox = await _get_or_connect_sandbox(
            sandbox_id,
            connect_if_missing=connect_if_missing,
        )
        await sandbox.files.move_files(entries)
        return StatusResponse(status="moved")

    @tool()
    async def file_replace_contents(
        sandbox_id: str,
        entries: list[ContentReplaceEntry],
        *,
        connect_if_missing: bool = False,
    ) -> list[ContentReplaceResult]:
        """Replace content inside files.

        Parameters:
            sandbox_id: Target sandbox identifier.
            entries: List of replace entries (path, old_content, new_content).
            connect_if_missing: Connect if sandbox not in local registry.

        Returns:
            List of replacement results with counts per file.
        """
        sandbox = await _get_or_connect_sandbox(
            sandbox_id,
            connect_if_missing=connect_if_missing,
        )
        return await sandbox.files.replace_contents_detailed(entries)

    @tool()
    async def sandbox_get_endpoint(
        sandbox_id: str,
        port: int,
        *,
        connect_if_missing: bool = False,
    ) -> SandboxEndpoint:
        """Get a sandbox network endpoint for a specific port.

        Parameters:
            sandbox_id: Target sandbox identifier.
            port: Port number inside the sandbox.
            connect_if_missing: Connect if sandbox not in local registry.

        Returns:
            Endpoint info dict.
        """
        sandbox = await _get_or_connect_sandbox(
            sandbox_id,
            connect_if_missing=connect_if_missing,
        )
        endpoint = await sandbox.get_endpoint(port)
        return endpoint

    @tool()
    async def snapshot_create(
        sandbox_id: str,
        *,
        name: str | None = None,
        mode: Literal["full", "rootfsOnly"] | None = None,
    ) -> SnapshotInfo:
        """Start a snapshot of a sandbox.

        Poll snapshot_get until the returned status is Ready before passing
        its ID to sandbox_create as snapshot_id. The sandbox does not need to
        be registered in this session. Some runtimes only reply once the
        snapshot is taken, which can outlast the default request timeout; if
        this call times out, check snapshot_list for the sandbox before
        retrying, since the snapshot may still have been created.

        Parameters:
            sandbox_id: Source sandbox identifier.
            name: Optional snapshot name.
            mode: "full" (server default) is the most complete capture the
                runtime supports: on Fast Sandbox it also keeps memory and
                process state, while Docker and Kubernetes snapshots keep the
                filesystem only and do not restore running processes.
                "rootfsOnly" keeps only the writable filesystem and requires
                the Fast Sandbox backend.

        Returns:
            Snapshot info, including its id and current status.

        Example:
            result = await snapshot_create(sandbox_id="sbx_123", name="before-upgrade")
        """
        manager = await SandboxManager.create(
            connection_config=_borrowed_config(state)
        )
        try:
            return await manager.create_snapshot(sandbox_id, name=name, mode=mode)
        except SandboxException as exc:
            if exc.error.code != SandboxError.TIMEOUT:
                raise
            # The server may finish the snapshot after the client gives up;
            # a blind retry would take a second one.
            raise ToolError(
                f"{exc} The snapshot may still have been created: call "
                f"snapshot_list with filter.sandbox_id={sandbox_id!r} before "
                "retrying, or raise --request-timeout-seconds."
            ) from exc
        finally:
            await manager.close()

    @tool()
    async def snapshot_get(
        snapshot_id: str,
    ) -> SnapshotInfo:
        """Fetch snapshot info by ID, including its status.

        Parameters:
            snapshot_id: Target snapshot identifier.

        Returns:
            Snapshot info dict from the SDK.
        """
        manager = await SandboxManager.create(
            connection_config=_borrowed_config(state)
        )
        try:
            return await manager.get_snapshot(snapshot_id)
        finally:
            await manager.close()

    @tool()
    async def snapshot_list(
        *,
        filter: SnapshotFilter | None = None,
    ) -> PagedSnapshotInfos:
        """List snapshots matching filter criteria.

        Parameters:
            filter: SnapshotFilter object (sandbox_id, name, states, page, page_size).

        Returns:
            Paginated snapshot list.
        """
        manager = await SandboxManager.create(
            connection_config=_borrowed_config(state)
        )
        try:
            return await manager.list_snapshots(filter or SnapshotFilter())
        finally:
            await manager.close()

    @tool()
    async def snapshot_delete(
        snapshot_id: str,
    ) -> StatusResponse:
        """Delete a snapshot by ID.

        Sandboxes already restored from the snapshot are not affected, but it
        can no longer be passed to sandbox_create.

        Parameters:
            snapshot_id: Target snapshot identifier.

        Returns:
            {"status": "deleted"} when successful.
        """
        manager = await SandboxManager.create(
            connection_config=_borrowed_config(state)
        )
        try:
            await manager.delete_snapshot(snapshot_id)
        finally:
            await manager.close()
        return StatusResponse(status="deleted")

    @tool()
    async def template_get(
        template_id: str,
    ) -> TemplateInfo:
        """Fetch a Fast Sandbox template by ID, with its latest build status.

        Only templates whose status phase is Succeeded can be passed to
        sandbox_create as template_id.

        Parameters:
            template_id: Target template identifier.

        Returns:
            Template info dict from the SDK.
        """
        manager = await SandboxManager.create(
            connection_config=_borrowed_config(state)
        )
        try:
            return await manager.get_template(template_id)
        finally:
            await manager.close()

    @tool()
    async def template_list(
        *,
        filter: TemplateFilter | None = None,
    ) -> PagedTemplateInfos:
        """List Fast Sandbox templates matching filter criteria.

        Use it to find a template_id for sandbox_create. Building and deleting
        templates is left to the SDKs and CLI.

        Parameters:
            filter: TemplateFilter object (metadata, page, page_size).

        Returns:
            Paginated template list.
        """
        manager = await SandboxManager.create(
            connection_config=_borrowed_config(state)
        )
        try:
            return await manager.list_templates(filter or TemplateFilter())
        finally:
            await manager.close()

    return state


def create_server(connection_config: ConnectionConfig | None = None) -> MCPServer:
    """Create the MCP server instance for OpenSandbox."""
    states: list[ServerState] = []

    @asynccontextmanager
    async def _lifespan(_server: MCPServer) -> AsyncIterator[None]:
        try:
            yield
        finally:
            for s in states:
                await s.aclose()

    mcp = MCPServer(
        "OpenSandbox Sandbox",
        instructions=(
            "Use these tools to create and manage isolated sandboxes. "
            "Always keep track of the sandbox_id returned by sandbox_create/connect. "
            "Use command_run for execution, file_read/file_write for file IO, and "
            "sandbox_kill to terminate remote sandboxes. Use sandbox_get_endpoint to "
            "expose sandbox ports; for large files, prefer range reads. "
            "Use template_list to find a template_id for sandbox_create, and "
            "snapshot_create then snapshot_get (until Ready) to checkpoint a sandbox "
            "that sandbox_create can restore with snapshot_id. "
            "For command_run with background=True, poll command_get_status and read "
            "new output with command_get_logs, passing back the returned cursor; "
            "once the status reports running=false, read the logs one last time."
        ),
        lifespan=_lifespan,
    )
    states.append(register_tools(mcp, connection_config=connection_config))
    return mcp
