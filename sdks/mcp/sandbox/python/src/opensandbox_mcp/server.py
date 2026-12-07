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
    RunCommandOpts,
)
from opensandbox.models.filesystem import (
    ContentReplaceEntry,
    ContentReplaceResult,
    DirectoryListEntry,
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


MAX_DIRECTORY_LIST_DEPTH = 16
MAX_FILE_INFO_PATHS = 100


def _validate_non_blank(value: str, field_name: str) -> None:
    if not isinstance(value, str) or not value.strip():
        raise ToolError(f"{field_name} must be a non-blank string.")


def _parse_positive_duration_seconds(value: float, field_name: str) -> timedelta:
    if (
        isinstance(value, bool)
        or not isinstance(value, (int, float))
        or not math.isfinite(value)
        or value <= 0
    ):
        raise ToolError(f"{field_name} must be a positive finite number.")
    try:
        delta = timedelta(seconds=value)
    except (OverflowError, ValueError) as exc:
        raise ToolError(f"{field_name} is out of supported range.") from exc
    if delta <= timedelta(0):
        raise ToolError(f"{field_name} is too small; must be at least 1 microsecond.")
    return delta


def _parse_positive_duration_ms(value: int | float, field_name: str) -> timedelta:
    if (
        isinstance(value, bool)
        or not isinstance(value, (int, float))
        or not math.isfinite(value)
        or value <= 0
    ):
        raise ToolError(f"{field_name} must be a positive finite number.")
    try:
        delta = timedelta(milliseconds=value)
    except (OverflowError, ValueError) as exc:
        raise ToolError(f"{field_name} is out of supported range.") from exc
    if delta <= timedelta(0):
        raise ToolError(f"{field_name} is too small; must be at least 1 microsecond.")
    return delta


def _is_non_mutating_pause_error(exc: BaseException) -> bool:
    if not isinstance(exc, SandboxException):
        return False
    status_code = getattr(exc, "status_code", None)
    return isinstance(status_code, int) and status_code in (
        400,
        401,
        403,
        501,
    )


@dataclass
class _LifecycleLockEntry:
    lock: asyncio.Lock = field(default_factory=asyncio.Lock)
    waiters: int = 0


class _LifecycleLockGuard:
    def __init__(
        self, locks: dict[str, _LifecycleLockEntry], sandbox_id: str
    ) -> None:
        self._locks = locks
        self._sandbox_id = sandbox_id
        self._entry: _LifecycleLockEntry | None = None

    async def __aenter__(self) -> None:
        entry = self._locks.get(self._sandbox_id)
        if entry is None:
            entry = _LifecycleLockEntry()
            self._locks[self._sandbox_id] = entry
        entry.waiters += 1
        self._entry = entry
        try:
            await entry.lock.acquire()
        except BaseException:
            entry.waiters -= 1
            if entry.waiters == 0 and self._locks.get(self._sandbox_id) is entry:
                self._locks.pop(self._sandbox_id, None)
            self._entry = None
            raise

    async def __aexit__(
        self,
        exc_type: type[BaseException] | None,
        exc: BaseException | None,
        tb: object | None,
    ) -> None:
        entry = self._entry
        if entry is None:
            return
        self._entry = None
        entry.lock.release()
        entry.waiters -= 1
        if entry.waiters == 0 and self._locks.get(self._sandbox_id) is entry:
            self._locks.pop(self._sandbox_id, None)


@dataclass
class _PauseResumeController:
    """Serializes per-sandbox pause/resume and retires pre-transition connect tasks."""

    locks: dict[str, _LifecycleLockEntry] = field(default_factory=dict)
    pausing_ids: dict[str, int] = field(default_factory=dict)
    stale_connect_tasks: set[asyncio.Task[object]] = field(default_factory=set)
    cleanup_scheduled_tasks: set[asyncio.Task[object]] = field(
        default_factory=set
    )
    explicit_connects: dict[str, set[asyncio.Task[object]]] = field(
        default_factory=dict
    )
    all_explicit_tasks: set[asyncio.Task[object]] = field(default_factory=set)
    retired_explicit_tasks: set[asyncio.Task[object]] = field(default_factory=set)
    rejected_sandboxes: dict[asyncio.Task[object], list[Sandbox]] = field(
        default_factory=dict
    )
    background_tasks: set[asyncio.Task[None]] = field(default_factory=set)

    def guard(self, sandbox_id: str) -> _LifecycleLockGuard:
        return _LifecycleLockGuard(self.locks, sandbox_id)

    def begin_pause_fence(self, sandbox_id: str) -> None:
        self.pausing_ids[sandbox_id] = self.pausing_ids.get(sandbox_id, 0) + 1

    def end_pause_fence(self, sandbox_id: str) -> None:
        remaining = self.pausing_ids.get(sandbox_id, 0) - 1
        if remaining > 0:
            self.pausing_ids[sandbox_id] = remaining
        else:
            self.pausing_ids.pop(sandbox_id, None)

    def retire_explicit_connects(self, sandbox_id: str) -> None:
        tasks = self.explicit_connects.pop(sandbox_id, None)
        if not tasks:
            return
        for task in tasks:
            if not task.done():
                self.stale_connect_tasks.add(task)
                self.retired_explicit_tasks.add(task)

    async def run_explicit_connect(self, func, *args, **kwargs):
        target_id = args[0] if args else kwargs.get("sandbox_id")
        current = asyncio.current_task()
        if not isinstance(target_id, str) or not target_id or current is None:
            return await func(*args, **kwargs)
        if target_id in self.pausing_ids:
            raise ToolError(
                f"Sandbox {target_id} is currently pausing; wait for pause to finish and call sandbox_resume."
            )
        bucket = self.explicit_connects.setdefault(target_id, set())
        bucket.add(current)
        self.all_explicit_tasks.add(current)
        failed = False
        try:
            result = await func(*args, **kwargs)
        except BaseException:
            failed = True
            raise
        finally:
            self.all_explicit_tasks.discard(current)
            active_bucket = self.explicit_connects.get(target_id)
            if active_bucket is not None:
                active_bucket.discard(current)
                if not active_bucket:
                    self.explicit_connects.pop(target_id, None)
            self.stale_connect_tasks.discard(current)
            was_retired = (
                current in self.retired_explicit_tasks
                or target_id in self.pausing_ids
            )
            self.retired_explicit_tasks.discard(current)
            rejected = self.rejected_sandboxes.pop(current, [])
            for sbx in rejected:
                await asyncio.shield(sbx.close())
        if was_retired and not failed:
            raise ToolError(
                f"Sandbox {target_id} underwent a pause/resume transition while connecting; retry sandbox_connect if needed."
            )
        return result

    def schedule_task_cleanup(self, task: asyncio.Task[object]) -> None:
        if task in self.all_explicit_tasks or task in self.cleanup_scheduled_tasks:
            return
        self.cleanup_scheduled_tasks.add(task)
        cleanup = asyncio.create_task(self._close_when_done(task))
        self.background_tasks.add(cleanup)
        cleanup.add_done_callback(self.background_tasks.discard)

    def mark_stale_connect(
        self, task: asyncio.Task[Sandbox | Exception]
    ) -> bool:
        if task.done() or task in self.stale_connect_tasks:
            return False
        self.stale_connect_tasks.add(task)
        self.schedule_task_cleanup(task)
        return True

    async def _close_when_done(
        self, task: asyncio.Task[object]
    ) -> None:
        try:
            result = await task
        except BaseException:
            return
        finally:
            self.stale_connect_tasks.discard(task)
            self.cleanup_scheduled_tasks.discard(task)
            rejected = self.rejected_sandboxes.pop(task, [])
            for sbx in rejected:
                await asyncio.shield(sbx.close())
        if isinstance(result, BaseException) or any(
            result is sbx for sbx in rejected
        ):
            return
        close_fn = getattr(result, "close", None)
        if callable(close_fn):
            maybe_coro = close_fn()
            if asyncio.iscoroutine(maybe_coro):
                await maybe_coro

    async def retire_connect_tasks(
        self,
        tasks: list[asyncio.Task[Sandbox | Exception]],
        *,
        skip_sandboxes: tuple[Sandbox | None, ...] = (),
        shield_close: bool = False,
    ) -> None:
        done_sandboxes: list[Sandbox] = []
        for task in tasks:
            if task.done():
                if (
                    task not in self.cleanup_scheduled_tasks
                    and not task.cancelled()
                    and task.exception() is None
                ):
                    late = task.result()
                    if not isinstance(late, BaseException) and all(
                        late is not skipped for skipped in skip_sandboxes
                    ):
                        done_sandboxes.append(late)
            else:
                self.mark_stale_connect(task)
        for late in done_sandboxes:
            if shield_close:
                await asyncio.shield(late.close())
            else:
                await late.close()


class _GuardedSandboxDict(dict[str, Sandbox]):
    """Blocks retired or mid-pause connect tasks from overwriting newer registry state."""

    def __init__(
        self,
        initial: dict[str, Sandbox],
        controller: _PauseResumeController,
    ) -> None:
        super().__init__(initial)
        self.controller = controller

    def get(self, key: str, default: object = None) -> object:  # type: ignore[override]
        if key in self.controller.pausing_ids:
            return default
        if self.controller.stale_connect_tasks:
            current = asyncio.current_task()
            if current is not None and current in self.controller.stale_connect_tasks:
                return default
        return super().get(key, default)

    def __setitem__(self, key: str, value: Sandbox) -> None:
        if key in self.controller.pausing_ids:
            current = asyncio.current_task()
            if current is not None:
                self.controller.rejected_sandboxes.setdefault(current, []).append(
                    value
                )
                self.controller.schedule_task_cleanup(current)
            return
        if self.controller.stale_connect_tasks:
            current = asyncio.current_task()
            if current is not None and current in self.controller.stale_connect_tasks:
                self.controller.rejected_sandboxes.setdefault(current, []).append(
                    value
                )
                return
        super().__setitem__(key, value)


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
    if isinstance(state.sandboxes, _GuardedSandboxDict):
        pause_resume_controller = state.sandboxes.controller
    else:
        pause_resume_controller = _PauseResumeController()
        state.sandboxes = _GuardedSandboxDict(
            state.sandboxes, pause_resume_controller
        )

    def tool():
        def decorator(func):
            raw_name = func.__name__
            if name_prefix:
                func.__name__ = f"{name_prefix}{func.__name__}"

            # MCP 2.x reports any exception other than ToolError as a bare
            # "Error executing tool"; SDK errors (not found, auth, ...) are
            # expected outcomes the client needs to see.
            @functools.wraps(func)
            async def wrapper(*args, **kwargs):
                try:
                    if raw_name == "sandbox_connect":
                        return await pause_resume_controller.run_explicit_connect(
                            func, *args, **kwargs
                        )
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
            if sandbox_id in pause_resume_controller.pausing_ids:
                raise ToolError(
                    f"Sandbox {sandbox_id} is currently pausing; wait for pause to finish and call sandbox_resume."
                )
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
        if sandbox_id in pause_resume_controller.pausing_ids:
            if task not in pause_resume_controller.cleanup_scheduled_tasks:
                await asyncio.shield(result.close())
            raise ToolError(
                f"Sandbox {sandbox_id} is currently pausing; wait for pause to finish and call sandbox_resume."
            )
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
    async def sandbox_pause(
        sandbox_id: str,
        *,
        wait: bool = False,
        timeout_seconds: float = 300,
        poll_interval_ms: int = 500,
    ) -> StatusResponse:
        """Pause a running sandbox while preserving its state.

        The server accepts pause requests asynchronously (HTTP 202) on
        snapshot-backed runtimes such as Kubernetes (Running -> Pausing ->
        Paused). By default (wait=False), this tool returns
        {"status": "pause_accepted"} as soon as the request is accepted; pass
        wait=True (or poll sandbox_get_info until status.state == "Paused")
        before calling sandbox_resume.

        Evicts and closes any cached client for this sandbox once pause is
        accepted (or on state-conflict/ambiguous errors or cancellations)
        because sandbox endpoints may change when resumed later.

        Parameters:
            sandbox_id: Target sandbox identifier.
            wait: If True, poll sandbox_get_info until state reaches "Paused".
            timeout_seconds: Max seconds to wait when wait=True (> 0).
            poll_interval_ms: Polling interval in milliseconds when wait=True (> 0).

        Returns:
            {"status": "pause_accepted"} when wait=False, or
            {"status": "paused"} once terminal Paused state is confirmed when wait=True.
        """
        _validate_non_blank(sandbox_id, "sandbox_id")
        if not isinstance(wait, bool):
            raise ToolError("wait must be a boolean.")
        timeout_delta = _parse_positive_duration_seconds(
            timeout_seconds, "timeout_seconds"
        )
        poll_delta = _parse_positive_duration_ms(
            poll_interval_ms, "poll_interval_ms"
        )

        async with pause_resume_controller.guard(sandbox_id):
            fence_active = False
            manager: SandboxManager | None = None
            try:
                cached = await state.get(sandbox_id)
                should_evict = True
                pause_accepted = False
                try:
                    if cached is None:
                        init_manager = await SandboxManager.create(
                            connection_config=_borrowed_config(state)
                        )
                        try:
                            await init_manager.pause_sandbox(sandbox_id)
                        finally:
                            await asyncio.shield(init_manager.close())
                    else:
                        await cached.pause()
                    pause_accepted = True
                except BaseException as exc:
                    if _is_non_mutating_pause_error(exc):
                        should_evict = False
                    raise
                finally:
                    if should_evict:
                        if pause_accepted and wait:
                            pause_resume_controller.begin_pause_fence(sandbox_id)
                            fence_active = True
                        evicted: Sandbox | None = None
                        inflight_tasks: list[asyncio.Task[Sandbox | Exception]] = []
                        # Synchronous cleanup so CancelledError cannot skip eviction.
                        pause_resume_controller.retire_explicit_connects(sandbox_id)
                        evicted = dict.pop(state.sandboxes, sandbox_id, None)
                        inflight = state.connecting.pop(sandbox_id, None)
                        if inflight is not None:
                            pause_resume_controller.mark_stale_connect(inflight)
                            inflight_tasks.append(inflight)
                        try:
                            if evicted is not None:
                                await asyncio.shield(evicted.close())
                        finally:
                            await pause_resume_controller.retire_connect_tasks(
                                inflight_tasks,
                                skip_sandboxes=(evicted,),
                                shield_close=True,
                            )

                if not wait:
                    return StatusResponse(status="pause_accepted")

                loop = asyncio.get_running_loop()
                deadline = loop.time() + timeout_delta.total_seconds()
                poll_seconds = poll_delta.total_seconds()
                last_state = "unknown"
                remaining = deadline - loop.time()
                if remaining <= 0:
                    raise ToolError(
                        f"Timed out after {timeout_seconds}s waiting for sandbox "
                        f"{sandbox_id} to reach Paused (last state={last_state})."
                    )
                try:
                    manager = await asyncio.wait_for(
                        SandboxManager.create(
                            connection_config=_borrowed_config(state)
                        ),
                        timeout=remaining,
                    )
                except (asyncio.TimeoutError, TimeoutError) as exc:
                    raise ToolError(
                        f"Timed out after {timeout_seconds}s waiting for sandbox "
                        f"{sandbox_id} to reach Paused (last state={last_state})."
                    ) from exc
                saw_non_running = False
                while True:
                    remaining = deadline - loop.time()
                    if remaining <= 0:
                        raise ToolError(
                            f"Timed out after {timeout_seconds}s waiting for sandbox "
                            f"{sandbox_id} to reach Paused (last state={last_state})."
                        )
                    try:
                        info = await asyncio.wait_for(
                            manager.get_sandbox_info(sandbox_id),
                            timeout=remaining,
                        )
                    except (asyncio.TimeoutError, TimeoutError) as exc:
                        raise ToolError(
                            f"Timed out after {timeout_seconds}s waiting for sandbox "
                            f"{sandbox_id} to reach Paused (last state={last_state})."
                        ) from exc
                    state_str = (info.status.state or "").strip()
                    state_upper = state_str.upper()
                    reason_str = (info.status.reason or "").strip()
                    reason_upper = reason_str.upper()
                    last_state = state_str or "unknown"
                    detail = (
                        f": {info.status.message}" if info.status.message else ""
                    )
                    if state_upper == "PAUSED":
                        return StatusResponse(status="paused")
                    if (
                        reason_str == "PauseFailed"
                        or ("PAUSE" in reason_upper and "FAIL" in reason_upper)
                        or state_upper in (
                            "FAILED",
                            "TERMINATED",
                            "COMPLETED",
                            "STOPPING",
                        )
                    ):
                        raise ToolError(
                            f"Sandbox {sandbox_id} failed to pause "
                            f"(state={last_state}, reason={reason_str or 'unknown'}){detail}"
                        )
                    if state_upper == "RUNNING":
                        if saw_non_running:
                            raise ToolError(
                                f"Sandbox {sandbox_id} failed to pause: state returned "
                                f"to {last_state} instead of Paused "
                                f"(reason={reason_str or 'unknown'}){detail}"
                            )
                    elif state_upper:
                        saw_non_running = True
                    remaining = deadline - loop.time()
                    if remaining <= 0:
                        raise ToolError(
                            f"Timed out after {timeout_seconds}s waiting for sandbox "
                            f"{sandbox_id} to reach Paused (last state={last_state})."
                        )
                    await asyncio.sleep(min(poll_seconds, remaining))
            finally:
                try:
                    if fence_active:
                        # Atomically retire any connects started while the fence was active before lifting it.
                        final_tasks: list[asyncio.Task[Sandbox | Exception]] = []
                        pause_resume_controller.retire_explicit_connects(sandbox_id)
                        final_evicted = dict.pop(state.sandboxes, sandbox_id, None)
                        final_inflight = state.connecting.pop(sandbox_id, None)
                        if final_inflight is not None:
                            pause_resume_controller.mark_stale_connect(final_inflight)
                            final_tasks.append(final_inflight)
                        pause_resume_controller.end_pause_fence(sandbox_id)
                        fence_active = False
                        try:
                            if final_evicted is not None:
                                await asyncio.shield(final_evicted.close())
                        finally:
                            await pause_resume_controller.retire_connect_tasks(
                                final_tasks,
                                skip_sandboxes=(final_evicted,),
                                shield_close=True,
                            )
                finally:
                    if manager is not None:
                        await asyncio.shield(manager.close())

    @tool()
    async def sandbox_resume(
        sandbox_id: str,
        *,
        resume_timeout_seconds: float = 30,
        health_check_polling_interval_ms: int = 200,
        skip_health_check: bool = False,
    ) -> SandboxInfoResponse:
        """Resume a paused sandbox and register a fresh client locally.

        Performs the server-side resume, re-resolves sandbox endpoints, waits
        for readiness unless skip_health_check=True, and replaces any prior
        cached client in this MCP session.

        Parameters:
            sandbox_id: Paused sandbox identifier.
            resume_timeout_seconds: Max time in seconds to wait for endpoint
                publication and readiness (> 0).
            health_check_polling_interval_ms: Interval between readiness checks
                in milliseconds (> 0).
            skip_health_check: If True, return after endpoints are published
                without waiting for health checks.

        Returns:
            SandboxInfoResponse with:
                sandbox_id: The resumed sandbox identifier.
                info: Sandbox info payload from the SDK.
        """
        _validate_non_blank(sandbox_id, "sandbox_id")
        if not isinstance(skip_health_check, bool):
            raise ToolError("skip_health_check must be a boolean.")
        resume_timeout_delta = _parse_positive_duration_seconds(
            resume_timeout_seconds, "resume_timeout_seconds"
        )
        polling_interval_delta = _parse_positive_duration_ms(
            health_check_polling_interval_ms, "health_check_polling_interval_ms"
        )

        async with pause_resume_controller.guard(sandbox_id):
            pre_inflight: list[asyncio.Task[Sandbox | Exception]] = []
            async with state.lock:
                pause_resume_controller.retire_explicit_connects(sandbox_id)
                pre_existing = state.sandboxes.get(sandbox_id)
                prior_connect = state.connecting.pop(sandbox_id, None)
                if prior_connect is not None:
                    pause_resume_controller.mark_stale_connect(prior_connect)
                    pre_inflight.append(prior_connect)
            await pause_resume_controller.retire_connect_tasks(
                pre_inflight,
                skip_sandboxes=(pre_existing,),
                shield_close=True,
            )

            sandbox: Sandbox | None = None
            registered = False
            previous: Sandbox | None = None
            stale_alias: Sandbox | None = None
            post_inflight: list[asyncio.Task[Sandbox | Exception]] = []
            try:
                sandbox = await Sandbox.resume(
                    sandbox_id,
                    connection_config=_borrowed_config(state),
                    resume_timeout=resume_timeout_delta,
                    health_check_polling_interval=polling_interval_delta,
                    skip_health_check=skip_health_check,
                )
                info = await sandbox.get_info()
                if (
                    getattr(getattr(info, "status", None), "state", "") or ""
                ).strip().upper() == "PAUSED":
                    raise ToolError(
                        f"Sandbox {sandbox_id} transitioned back to Paused before resume completed."
                    )
                async with state.lock:
                    for sid in {sandbox_id, sandbox.id}:
                        pause_resume_controller.retire_explicit_connects(sid)
                        task = state.connecting.pop(sid, None)
                        if task is not None:
                            pause_resume_controller.mark_stale_connect(task)
                            post_inflight.append(task)
                    if sandbox.id != sandbox_id:
                        stale_alias = state.sandboxes.pop(sandbox_id, None)
                    previous = state.sandboxes.get(sandbox.id)
                    state.sandboxes[sandbox.id] = sandbox
                    registered = True
            except BaseException:
                if not registered:
                    evicted_stale: list[Sandbox] = []
                    err_inflight: list[asyncio.Task[Sandbox | Exception]] = []
                    target_ids = (
                        {sandbox_id, sandbox.id}
                        if sandbox is not None
                        else {sandbox_id}
                    )
                    for sid in target_ids:
                        pause_resume_controller.retire_explicit_connects(sid)
                        task = state.connecting.pop(sid, None)
                        if task is not None:
                            pause_resume_controller.mark_stale_connect(task)
                            err_inflight.append(task)
                    if (
                        pre_existing is not None
                        and state.sandboxes.get(sandbox_id) is pre_existing
                    ):
                        popped = state.sandboxes.pop(sandbox_id, None)
                        if popped is not None:
                            evicted_stale.append(popped)
                    try:
                        if sandbox is not None:
                            await asyncio.shield(sandbox.close())
                    finally:
                        try:
                            for item in evicted_stale:
                                if item is not sandbox:
                                    await asyncio.shield(item.close())
                        finally:
                            await pause_resume_controller.retire_connect_tasks(
                                err_inflight,
                                skip_sandboxes=(sandbox, *evicted_stale),
                                shield_close=True,
                            )
                raise
            try:
                if (
                    stale_alias is not None
                    and stale_alias is not sandbox
                    and stale_alias is not previous
                ):
                    await asyncio.shield(stale_alias.close())
            finally:
                try:
                    if previous is not None and previous is not sandbox:
                        await asyncio.shield(previous.close())
                finally:
                    await pause_resume_controller.retire_connect_tasks(
                        post_inflight,
                        skip_sandboxes=(sandbox, stale_alias, previous),
                        shield_close=True,
                    )
            return SandboxInfoResponse(sandbox_id=sandbox.id, info=info)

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
        connect_if_missing: bool = False,
    ) -> Execution:
        """Run a command inside a sandbox.
        Parameters:
            sandbox_id: Target sandbox identifier.
            command: Shell command to execute (supports pipes/redirects).
            background: If True, run asynchronously and return immediately.
            working_directory: Working directory for the command.
            connect_if_missing: Connect if sandbox not in local registry.

        Returns:
            Execution result with id, exit code, and streamed logs; timing
            lives on the ``complete`` event (``execution_time_in_millis``).

        Example:
            result = await command_run("sbx_123", "ls -la", working_directory="/")
        """
        sandbox = await _get_or_connect_sandbox(
            sandbox_id,
            connect_if_missing=connect_if_missing,
        )
        opts = RunCommandOpts(
            background=background,
            working_directory=working_directory,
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
    async def file_list_directory(
        sandbox_id: str,
        path: str,
        *,
        depth: int | None = None,
        connect_if_missing: bool = False,
    ) -> list[EntryInfo]:
        """List directory entries inside the sandbox without spawning a shell.

        Returns immediate children by default (depth=1 on the server), sorted
        lexically. Symbolic links are reported with type="symlink" and are
        never traversed.

        Parameters:
            sandbox_id: Target sandbox identifier.
            path: Directory path to list.
            depth: Optional traversal depth (0..16; defaults to immediate
                children when omitted).
            connect_if_missing: Connect if sandbox not in local registry.

        Returns:
            List of EntryInfo objects (path, type, mode, owner, group, size,
            modified_at, created_at).
        """
        _validate_non_blank(sandbox_id, "sandbox_id")
        _validate_non_blank(path, "path")
        if not isinstance(connect_if_missing, bool):
            raise ToolError("connect_if_missing must be a boolean.")
        if depth is not None and (
            isinstance(depth, bool)
            or not isinstance(depth, int)
            or depth < 0
            or depth > MAX_DIRECTORY_LIST_DEPTH
        ):
            raise ToolError(
                f"depth must be an integer between 0 and {MAX_DIRECTORY_LIST_DEPTH}."
            )
        sandbox = await _get_or_connect_sandbox(
            sandbox_id,
            connect_if_missing=connect_if_missing,
        )
        return await sandbox.files.list_directory(
            DirectoryListEntry(path=path, depth=depth)
        )

    @tool()
    async def file_get_info(
        sandbox_id: str,
        paths: list[str],
        *,
        connect_if_missing: bool = False,
    ) -> dict[str, EntryInfo]:
        """Retrieve filesystem metadata for one or more paths inside the sandbox.

        Parameters:
            sandbox_id: Target sandbox identifier.
            paths: Non-empty list of file or directory paths (at most 100 per call).
            connect_if_missing: Connect if sandbox not in local registry.

        Returns:
            Mapping from path string to EntryInfo metadata (path, type, mode,
            owner, group, size, modified_at, created_at).
        """
        _validate_non_blank(sandbox_id, "sandbox_id")
        if not isinstance(connect_if_missing, bool):
            raise ToolError("connect_if_missing must be a boolean.")
        if not isinstance(paths, list) or not paths:
            raise ToolError(
                "paths must be a non-empty list of file or directory paths."
            )
        if len(paths) > MAX_FILE_INFO_PATHS:
            raise ToolError(
                f"paths must contain at most {MAX_FILE_INFO_PATHS} items per call."
            )
        for item in paths:
            if not isinstance(item, str) or not item.strip():
                raise ToolError("Each entry in paths must be a non-blank string.")
        sandbox = await _get_or_connect_sandbox(
            sandbox_id,
            connect_if_missing=connect_if_missing,
        )
        return await sandbox.files.get_file_info(paths)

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
            "For command_run with background=True, poll command_get_status and read "
            "new output with command_get_logs, passing back the returned cursor; "
            "once the status reports running=false, read the logs one last time."
        ),
    )
    register_tools(mcp, connection_config=connection_config)
    return mcp
