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
import functools
import math
from dataclasses import dataclass, field
from datetime import timedelta

from mcp.server.mcpserver import Context, MCPServer
from mcp.server.mcpserver.exceptions import ToolError
from opensandbox import Sandbox, SandboxManager
from opensandbox.config import ConnectionConfig
from opensandbox.exceptions import SandboxException
from opensandbox.models.execd import (
    CommandLogs,
    CommandStatus,
    Execution,
    ExecutionHandlers,
    ExecutionInit,
    ExecutionLogs,
    OutputMessage,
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
    SandboxEndpoint,
    SandboxFilter,
    SandboxImageAuth,
    SandboxImageSpec,
    SandboxInfo,
    SandboxMetrics,
    SandboxRenewResponse,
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

    async def add(self, sandbox: Sandbox) -> None:
        async with self.lock:
            self.sandboxes[sandbox.id] = sandbox

    async def get(self, sandbox_id: str) -> Sandbox | None:
        async with self.lock:
            return self.sandboxes.get(sandbox_id)

    async def remove(self, sandbox_id: str) -> Sandbox | None:
        async with self.lock:
            return self.sandboxes.pop(sandbox_id, None)


def _discard_connecting(
    state: ServerState, sandbox_id: str, task: asyncio.Task[Sandbox | Exception]
) -> None:
    # Only pop if this task is still the mapped entry (a stale callback
    # must not evict a newer connect).
    if state.connecting.get(sandbox_id) is task:
        state.connecting.pop(sandbox_id)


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
                except SandboxException as exc:
                    raise ToolError(str(exc)) from exc

            return mcp.tool()(wrapper)

        return decorator

    async def _connect_and_register(sandbox_id: str) -> Sandbox | Exception:
        # A failure is returned, not raised: once every caller is cancelled,
        # asyncio.shield (Python 3.14+) reports a failed task to the loop
        # exception handler, although nobody waits for it any more.
        try:
            sandbox = await Sandbox.connect(
                sandbox_id, connection_config=_borrowed_config(state)
            )
        except Exception as exc:
            return exc
        await state.add(sandbox)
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
                task = asyncio.ensure_future(_connect_and_register(sandbox_id))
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

    @tool()
    async def sandbox_create(
        image: str,
        ctx: Context[None, None] | None = None,
        *,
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

        This allocates a new sandbox instance using the OpenSandbox API and
        tracks it locally so subsequent tool calls can reuse it.

        Parameters:
            image: Container image reference (e.g., "python:3.11").
            ctx: MCP context for progress reporting (optional).
            auth_username: Registry username for private images.
            auth_password: Registry password/token for private images.
            timeout_seconds: Sandbox lifetime in seconds (absolute TTL).
            ready_timeout_seconds: Max time to wait for readiness checks.
            health_check_polling_interval_ms: Interval between health checks in ms.
            skip_health_check: If True, return before readiness checks complete.
            env: Environment variables for the sandbox.
            metadata: Custom metadata for the sandbox (string map).
            resource: Resource limits (cpu/memory/etc.) as string map.
            network_policy: Optional egress network policy (NetworkPolicy model).
                Example: NetworkPolicy(
                    default_action="deny",
                    egress=[{"action": "allow", "target": "pypi.org"}],
                )
            extensions: Opaque extension parameters passed through to the server.
            entrypoint: Entrypoint command list.

        Returns:
            SandboxInfoResponse with:
                sandbox_id: The new sandbox identifier.
                info: Sandbox info payload from the SDK.

        Raises:
            ValueError: If auth_username/auth_password are incomplete.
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
        image_spec = SandboxImageSpec(image=image, auth=image_auth)
        if ctx:
            await ctx.report_progress(
                progress=0.3, total=1.0, message="Creating sandbox"
            )
        sandbox = await Sandbox.create(
            image_spec,
            timeout=timedelta(seconds=timeout_seconds),
            ready_timeout=timedelta(seconds=ready_timeout_seconds),
            env=env,
            metadata=metadata,
            resource=resource,
            network_policy=network_policy,
            extensions=extensions,
            entrypoint=entrypoint,
            health_check_polling_interval=timedelta(
                milliseconds=health_check_polling_interval_ms
            ),
            skip_health_check=skip_health_check,
            connection_config=_borrowed_config(state),
        )
        await state.add(sandbox)
        if ctx:
            await ctx.report_progress(
                progress=0.8, total=1.0, message="Fetching sandbox info"
            )
        info = await sandbox.get_info()
        if ctx:
            await ctx.report_progress(progress=1.0, total=1.0, message="Done")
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
        sandbox = await Sandbox.connect(
            sandbox_id,
            connection_config=_borrowed_config(state),
            connect_timeout=timedelta(seconds=connect_timeout_seconds),
            health_check_polling_interval=timedelta(
                milliseconds=health_check_polling_interval_ms
            ),
            skip_health_check=skip_health_check,
        )
        await state.add(sandbox)
        info = await sandbox.get_info()
        return SandboxInfoResponse(sandbox_id=sandbox.id, info=info)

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
        sandbox = await state.remove(sandbox_id)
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
        max_output_bytes: int = DEFAULT_MAX_OUTPUT_BYTES,
        connect_if_missing: bool = False,
    ) -> CommandExecution:
        """Run a command inside a sandbox.

        Parameters:
            sandbox_id: Target sandbox identifier.
            command: Shell command to execute (supports pipes/redirects).
            background: If True, run asynchronously and return immediately.
            working_directory: Working directory for the command.
            timeout_seconds: Optional maximum execution time in seconds (> 0).
            max_output_bytes: Maximum UTF-8 bytes captured across foreground
                stdout/stderr (1..4194304, default 65536). Ignored when
                background=True.
            connect_if_missing: Connect if sandbox not in local registry.

        Returns:
            CommandExecution result with id, exit code, bounded logs, and
            truncation metadata (``truncated``, ``omitted_bytes``,
            ``stdout_truncated``, ``stderr_truncated``); timing lives on the
            ``complete`` event (``execution_time_in_millis``).

        Example:
            result = await command_run("sbx_123", "ls -la", working_directory="/")
        """
        timeout_delta: timedelta | None = None
        if timeout_seconds is not None:
            if (
                isinstance(timeout_seconds, bool)
                or not math.isfinite(timeout_seconds)
                or timeout_seconds <= 0
            ):
                raise ToolError("timeout_seconds must be a positive finite number.")
            try:
                timeout_delta = timedelta(seconds=timeout_seconds)
            except (OverflowError, ValueError) as exc:
                raise ToolError(
                    "timeout_seconds is out of supported range."
                ) from exc
            if timeout_delta < timedelta(milliseconds=1):
                timeout_delta = timedelta(milliseconds=1)
        if (
            isinstance(max_output_bytes, bool)
            or max_output_bytes < 1
            or max_output_bytes > MAX_FOREGROUND_OUTPUT_BYTES
        ):
            raise ToolError(
                f"max_output_bytes must be between 1 and {MAX_FOREGROUND_OUTPUT_BYTES}."
            )

        sandbox = await _get_or_connect_sandbox(
            sandbox_id,
            connect_if_missing=connect_if_missing,
        )
        opts = RunCommandOpts(
            background=background,
            working_directory=working_directory,
            timeout=timeout_delta,
        )
        if background:
            execution = await sandbox.commands.run(command, opts=opts)
            return _build_command_execution(execution)

        accumulator = _BoundedOutputAccumulator(max_output_bytes)
        handlers = ExecutionHandlers(
            skip_accumulation=True,
            on_init=accumulator.on_init,
            on_stdout=accumulator.on_stdout,
            on_stderr=accumulator.on_stderr,
        )
        execution = await sandbox.commands.run(
            command,
            opts=opts,
            handlers=handlers,
        )
        return _build_command_execution(execution, accumulator)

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
        replace_entries = [
            ContentReplaceEntry(**entry.model_dump(exclude_none=True))
            for entry in entries
        ]
        return await sandbox.files.replace_contents_detailed(replace_entries)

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

    return state


DEFAULT_MAX_OUTPUT_BYTES = 65_536
MAX_FOREGROUND_OUTPUT_BYTES = 4 * 1024 * 1024
MAX_STREAM_MESSAGES = 128


class CommandExecution(Execution):
    """Foreground/background command execution result with output budget metadata."""

    truncated: bool = Field(
        default=False,
        description=(
            "True when foreground stdout/stderr output exceeded max_output_bytes "
            "and trailing output was omitted."
        ),
    )
    omitted_bytes: int = Field(
        default=0,
        description=(
            "Total UTF-8 bytes omitted across stdout and stderr after reaching "
            "max_output_bytes."
        ),
    )
    stdout_truncated: bool = Field(
        default=False,
        description="True when stdout output was truncated.",
    )
    stderr_truncated: bool = Field(
        default=False,
        description="True when stderr output was truncated.",
    )


def _truncate_utf8_prefix(text: str, max_bytes: int) -> tuple[str, int, int]:
    """Slice ``text`` to at most ``max_bytes`` UTF-8 bytes without splitting codepoints."""
    encoded = text.encode("utf-8")
    total_bytes = len(encoded)
    if total_bytes <= max_bytes:
        return text, total_bytes, 0
    if max_bytes <= 0:
        return "", 0, total_bytes
    kept_text = encoded[:max_bytes].decode("utf-8", errors="ignore")
    kept_bytes = len(kept_text.encode("utf-8"))
    return kept_text, kept_bytes, total_bytes - kept_bytes


class _BoundedOutputAccumulator:
    """UTF-8-safe bounded output accumulator for foreground command streams."""

    def __init__(
        self,
        max_output_bytes: int,
        *,
        max_stream_messages: int = MAX_STREAM_MESSAGES,
    ) -> None:
        self.max_output_bytes = max_output_bytes
        self.max_stream_messages = max_stream_messages
        self.captured_bytes = 0
        self.omitted_bytes = 0
        self.stdout_truncated = False
        self.stderr_truncated = False
        self.stdout: list[OutputMessage] = []
        self.stderr: list[OutputMessage] = []
        self._stdout_tail = bytearray()
        self._stdout_tail_timestamp: int | None = None
        self._stderr_tail = bytearray()
        self._stderr_tail_timestamp: int | None = None
        self.init_id: str | None = None
        self.saw_stream_events = False
        self._budget_exhausted = False

    @property
    def truncated(self) -> bool:
        return self.stdout_truncated or self.stderr_truncated

    async def on_init(self, event: ExecutionInit) -> None:
        self.init_id = event.id

    async def on_stdout(self, message: OutputMessage) -> None:
        self.saw_stream_events = True
        self.append(message, is_stderr=False)

    async def on_stderr(self, message: OutputMessage) -> None:
        self.saw_stream_events = True
        self.append(message, is_stderr=True)

    def _record_kept(
        self,
        message: OutputMessage,
        kept_text: str,
        *,
        is_stderr: bool,
    ) -> None:
        target = self.stderr if is_stderr else self.stdout
        tail = self._stderr_tail if is_stderr else self._stdout_tail
        if len(target) < self.max_stream_messages - 1 and not tail:
            if kept_text is message.text:
                target.append(message)
            else:
                target.append(
                    OutputMessage(
                        text=kept_text,
                         timestamp=message.timestamp,
                         is_error=message.is_error,
                    )
                )
            return
        if not kept_text:
            return
        if is_stderr:
            if self._stderr_tail_timestamp is None:
                self._stderr_tail_timestamp = message.timestamp
        elif self._stdout_tail_timestamp is None:
            self._stdout_tail_timestamp = message.timestamp
        tail.extend(kept_text.encode("utf-8"))

    def append(self, message: OutputMessage, *, is_stderr: bool) -> None:
        text = message.text
        if self._budget_exhausted:
            byte_len = len(text) if text.isascii() else len(text.encode("utf-8"))
            if byte_len > 0:
                self.omitted_bytes += byte_len
                if is_stderr:
                    self.stderr_truncated = True
                else:
                    self.stdout_truncated = True
            return

        byte_len = len(text) if text.isascii() else len(text.encode("utf-8"))
        remaining = self.max_output_bytes - self.captured_bytes
        if byte_len <= remaining:
            self.captured_bytes += byte_len
            self._record_kept(message, text, is_stderr=is_stderr)
            return

        kept_text, kept_bytes, omitted = _truncate_utf8_prefix(text, remaining)
        self.captured_bytes += kept_bytes
        self.omitted_bytes += omitted
        self._budget_exhausted = True
        if is_stderr:
            self.stderr_truncated = True
        else:
            self.stdout_truncated = True
        if kept_text:
            self._record_kept(message, kept_text, is_stderr=is_stderr)

    def build_logs(self) -> ExecutionLogs:
        stdout = list(self.stdout)
        if self._stdout_tail:
            stdout.append(
                OutputMessage(
                    text=self._stdout_tail.decode("utf-8"),
                    timestamp=self._stdout_tail_timestamp or 0,
                    is_error=False,
                )
            )
        stderr = list(self.stderr)
        if self._stderr_tail:
            stderr.append(
                OutputMessage(
                    text=self._stderr_tail.decode("utf-8"),
                    timestamp=self._stderr_tail_timestamp or 0,
                    is_error=True,
                )
            )
        return ExecutionLogs(stdout=stdout, stderr=stderr)


def _build_command_execution(
    execution: Execution,
    accumulator: _BoundedOutputAccumulator | None = None,
) -> CommandExecution:
    if accumulator is None:
        return CommandExecution(
            id=execution.id,
            execution_count=execution.execution_count,
            result=execution.result,
            error=execution.error,
            complete=execution.complete,
            exit_code=execution.exit_code,
            logs=execution.logs,
        )
    if not accumulator.saw_stream_events and (
        execution.logs.stdout or execution.logs.stderr
    ):
        for message in execution.logs.stdout:
            accumulator.append(message, is_stderr=False)
        for message in execution.logs.stderr:
            accumulator.append(message, is_stderr=True)
    return CommandExecution(
        id=execution.id if execution.id is not None else accumulator.init_id,
        execution_count=execution.execution_count,
        result=execution.result,
        error=execution.error,
        complete=execution.complete,
        exit_code=execution.exit_code,
        logs=accumulator.build_logs(),
        truncated=accumulator.truncated,
        omitted_bytes=accumulator.omitted_bytes,
        stdout_truncated=accumulator.stdout_truncated,
        stderr_truncated=accumulator.stderr_truncated,
    )


def create_server(connection_config: ConnectionConfig | None = None) -> MCPServer:
    """Create the MCP server instance for OpenSandbox."""
    mcp = MCPServer(
        "OpenSandbox Sandbox",
        instructions=(
            "Use these tools to create and manage isolated sandboxes. "
            "Always keep track of the sandbox_id returned by sandbox_create/connect. "
            "Use command_run for execution, file_read/file_write for file IO, and "
            "sandbox_kill to terminate remote sandboxes. Use sandbox_get_endpoint to "
            "expose sandbox ports; for large files, prefer range reads. "
            "Foreground command_run caps captured stdout/stderr to max_output_bytes "
            "(64 KiB by default) and supports timeout_seconds; for large command "
            "outputs, redirect to a file or use background=True. "
            "For command_run with background=True, poll command_get_status and read "
            "new output with command_get_logs, passing back the returned cursor; "
            "once the status reports running=false, read the logs one last time."
        ),
    )
    register_tools(mcp, connection_config=connection_config)
    return mcp
