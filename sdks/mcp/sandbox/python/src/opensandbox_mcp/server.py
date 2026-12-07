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
import weakref
from collections.abc import Awaitable, Callable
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


def _validate_non_blank(value: str, field_name: str) -> None:
    if not isinstance(value, str) or not value.strip():
        raise ToolError(f"{field_name} must be a non-blank string.")


def _parse_positive_duration(value: int | float, field_name: str, *, unit: str) -> timedelta:
    if isinstance(value, bool) or not isinstance(value, (int, float)) or not math.isfinite(value) or value <= 0:
        raise ToolError(f"{field_name} must be a positive finite number.")
    try:
        delta = timedelta(seconds=value) if unit == "seconds" else timedelta(milliseconds=value)
    except (OverflowError, ValueError) as exc:
        raise ToolError(f"{field_name} is out of supported range.") from exc
    if delta <= timedelta(0):
        raise ToolError(f"{field_name} is too small; must be at least 1 microsecond.")
    return delta


def _is_non_mutating_pause_error(exc: BaseException) -> bool:
    status_code = getattr(exc, "status_code", None) if isinstance(exc, SandboxException) else None
    return isinstance(status_code, int) and status_code in (400, 401, 403, 501)


def _is_not_found_error(exc: BaseException) -> bool:
    status_code = getattr(exc, "status_code", None) if isinstance(exc, SandboxException) else None
    return isinstance(status_code, int) and status_code == 404


def _is_conflict_error(exc: BaseException) -> bool:
    status_code = getattr(exc, "status_code", None) if isinstance(exc, SandboxException) else None
    return isinstance(status_code, int) and status_code == 409


def _is_pause_failed_reason(reason_str: str) -> bool:
    reason_upper = reason_str.upper()
    return reason_str == "PauseFailed" or ("PAUSE" in reason_upper and "FAIL" in reason_upper)


@dataclass
class _LifecycleLockEntry:
    lock: asyncio.Lock = field(default_factory=asyncio.Lock)
    waiters: int = 0


class _LifecycleLockGuard:
    def __init__(self, locks: dict[str, _LifecycleLockEntry], sandbox_id: str) -> None:
        self._locks = locks
        self._sandbox_id = sandbox_id
        self._entry: _LifecycleLockEntry | None = None

    async def __aenter__(self) -> None:
        entry = self._locks.setdefault(self._sandbox_id, _LifecycleLockEntry())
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

    async def __aexit__(self, exc_type: object, exc: object, tb: object) -> None:
        entry, self._entry = self._entry, None
        if entry is not None:
            entry.lock.release()
            entry.waiters -= 1
            if entry.waiters == 0 and self._locks.get(self._sandbox_id) is entry:
                self._locks.pop(self._sandbox_id, None)


@dataclass
class _PauseResumeController:
    """Serializes per-sandbox pause/resume and fences data-plane connects across transitions."""

    locks: dict[str, _LifecycleLockEntry] = field(default_factory=dict)
    probe_locks: dict[str, _LifecycleLockEntry] = field(default_factory=dict)
    lifecycle_epochs: dict[str, int] = field(default_factory=dict)
    pausing_ids: dict[str, int] = field(default_factory=dict)
    resuming_ids: dict[str, int] = field(default_factory=dict)
    pause_pending_ids: set[str] = field(default_factory=set)
    pause_saw_non_running: set[str] = field(default_factory=set)
    stale_connect_tasks: set[asyncio.Task[object]] = field(default_factory=set)
    retired_connect_tasks: weakref.WeakSet[asyncio.Task[object]] = field(default_factory=weakref.WeakSet)
    cleanup_scheduled_tasks: set[asyncio.Task[object]] = field(default_factory=set)
    closed_sandboxes: weakref.WeakSet[object] = field(default_factory=weakref.WeakSet)
    explicit_connects: dict[str, set[asyncio.Task[object]]] = field(default_factory=dict)
    all_explicit_tasks: set[asyncio.Task[object]] = field(default_factory=set)
    retired_explicit_tasks: set[asyncio.Task[object]] = field(default_factory=set)
    rejected_sandboxes: dict[asyncio.Task[object], list[Sandbox]] = field(default_factory=dict)
    background_tasks: set[asyncio.Task[None]] = field(default_factory=set)

    def guard(self, sandbox_id: str) -> _LifecycleLockGuard:
        return _LifecycleLockGuard(self.locks, sandbox_id)

    def lifecycle_epoch(self, sandbox_id: str) -> int:
        return self.lifecycle_epochs.get(sandbox_id, 0)

    def _bump_epoch(self, sandbox_id: str) -> None:
        self.lifecycle_epochs[sandbox_id] = self.lifecycle_epochs.get(sandbox_id, 0) + 1

    def begin_pause_fence(self, sandbox_id: str) -> None:
        self._bump_epoch(sandbox_id)
        self.pausing_ids[sandbox_id] = self.pausing_ids.get(sandbox_id, 0) + 1

    def end_pause_fence(self, sandbox_id: str) -> None:
        if (rem := self.pausing_ids.get(sandbox_id, 0) - 1) > 0:
            self.pausing_ids[sandbox_id] = rem
        else:
            self.pausing_ids.pop(sandbox_id, None)

    def begin_resume_fence(self, sandbox_id: str) -> None:
        self._bump_epoch(sandbox_id)
        self.resuming_ids[sandbox_id] = self.resuming_ids.get(sandbox_id, 0) + 1

    def end_resume_fence(self, sandbox_id: str) -> None:
        if (rem := self.resuming_ids.get(sandbox_id, 0) - 1) > 0:
            self.resuming_ids[sandbox_id] = rem
        else:
            self.resuming_ids.pop(sandbox_id, None)

    def is_fenced(self, sandbox_id: str) -> bool:
        return sandbox_id in self.pausing_ids or sandbox_id in self.resuming_ids or sandbox_id in self.pause_pending_ids

    def raise_if_active_fence(self, sandbox_id: str, *, include_pending: bool = False) -> None:
        if sandbox_id in self.resuming_ids:
            raise ToolError(f"Sandbox {sandbox_id} is currently resuming; wait for sandbox_resume to finish.")
        if sandbox_id in self.pausing_ids or (include_pending and sandbox_id in self.pause_pending_ids):
            raise ToolError(
                f"Sandbox {sandbox_id} is currently pausing; wait for pause to finish and call sandbox_resume."
            )

    def mark_pause_pending(
        self, sandbox_id: str, *, allow_settled_running: bool = False
    ) -> None:
        self._bump_epoch(sandbox_id)
        self.pause_pending_ids.add(sandbox_id)
        if allow_settled_running:
            self.pause_saw_non_running.add(sandbox_id)
        else:
            self.pause_saw_non_running.discard(sandbox_id)

    def clear_pause_pending(self, sandbox_id: str) -> None:
        self._bump_epoch(sandbox_id)
        self.pause_pending_ids.discard(sandbox_id)
        self.pause_saw_non_running.discard(sandbox_id)

    def observe_status(
        self, sandbox_id: str, info: SandboxInfo, *, expected_epoch: int | None = None
    ) -> str:
        if expected_epoch is not None and expected_epoch != self.lifecycle_epoch(sandbox_id):
            if sandbox_id in self.resuming_ids:
                return "resuming"
            return "pausing" if self.is_fenced(sandbox_id) else "ready"
        if sandbox_id not in self.pause_pending_ids:
            return "ready"
        state_str = (getattr(getattr(info, "status", None), "state", "") or "").strip()
        state_upper = state_str.upper()
        reason_str = (getattr(getattr(info, "status", None), "reason", "") or "").strip()
        if _is_pause_failed_reason(reason_str):
            self.clear_pause_pending(sandbox_id)
            return "ready"
        if state_upper in ("FAILED", "TERMINATED", "COMPLETED", "STOPPING"):
            self.clear_pause_pending(sandbox_id)
            return "terminal"
        if state_upper == "PAUSING":
            self.pause_saw_non_running.add(sandbox_id)
            return "pausing"
        if state_upper == "PAUSED":
            self.pause_saw_non_running.add(sandbox_id)
            return "paused"
        if state_upper == "RESUMING":
            self.pause_saw_non_running.add(sandbox_id)
            return "resuming"
        if state_upper == "RUNNING":
            if sandbox_id in self.pause_saw_non_running:
                self.clear_pause_pending(sandbox_id)
                return "ready"
            return "pausing"
        if state_upper:
            self.pause_saw_non_running.add(sandbox_id)
        return "pausing"

    async def close_sandbox_once(self, sbx: object, *, shield: bool = True) -> None:
        if sbx is None or isinstance(sbx, BaseException) or sbx in self.closed_sandboxes:
            return
        self.closed_sandboxes.add(sbx)
        close_fn = getattr(sbx, "close", None)
        if callable(close_fn):
            maybe_coro = close_fn()
            if asyncio.iscoroutine(maybe_coro):
                if shield:
                    await asyncio.shield(maybe_coro)
                else:
                    await maybe_coro

    def retire_explicit_connects(self, sandbox_id: str) -> None:
        tasks = self.explicit_connects.pop(sandbox_id, None)
        if not tasks:
            return
        for task in tasks:
            if not task.done():
                self.stale_connect_tasks.add(task)
                self.retired_connect_tasks.add(task)
                self.retired_explicit_tasks.add(task)

    async def run_explicit_connect(
        self,
        func,
        *args,
        probe_pending: Callable[[str], Awaitable[None]],
        **kwargs,
    ):
        target_id = args[0] if args else kwargs.get("sandbox_id")
        current = asyncio.current_task()
        if not isinstance(target_id, str) or not target_id or current is None:
            return await func(*args, **kwargs)
        self.raise_if_active_fence(target_id)
        if target_id in self.pause_pending_ids:
            await probe_pending(target_id)
        self.raise_if_active_fence(target_id, include_pending=True)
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
                or self.is_fenced(target_id)
            )
            self.retired_explicit_tasks.discard(current)
            rejected = self.rejected_sandboxes.pop(current, [])
            for sbx in rejected:
                await self.close_sandbox_once(sbx, shield=True)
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
        self.retired_connect_tasks.add(task)
        if task.done() or task in self.stale_connect_tasks:
            return False
        self.stale_connect_tasks.add(task)
        self.schedule_task_cleanup(task)
        return True

    async def _close_when_done(self, task: asyncio.Task[object]) -> None:
        try:
            result = await task
        except BaseException:
            return
        finally:
            self.stale_connect_tasks.discard(task)
            self.cleanup_scheduled_tasks.discard(task)
            rejected = self.rejected_sandboxes.pop(task, [])
            for sbx in rejected:
                await self.close_sandbox_once(sbx, shield=True)
        await self.close_sandbox_once(result, shield=False)

    async def retire_connect_tasks(
        self,
        tasks: list[asyncio.Task[Sandbox | Exception]],
        *,
        skip_sandboxes: tuple[Sandbox | None, ...] = (),
        shield_close: bool = False,
    ) -> None:
        done_sandboxes: list[Sandbox] = []
        for task in tasks:
            self.retired_connect_tasks.add(task)
            if task.done():
                if not task.cancelled() and task.exception() is None:
                    late = task.result()
                    if not isinstance(late, BaseException) and all(
                        late is not skipped for skipped in skip_sandboxes
                    ):
                        done_sandboxes.append(late)
            else:
                self.mark_stale_connect(task)
        for late in done_sandboxes:
            await self.close_sandbox_once(late, shield=shield_close)


class _GuardedSandboxDict(dict[str, Sandbox]):
    """Blocks retired or mid-transition connect tasks from exposing or overwriting registry state."""

    def __init__(
        self,
        initial: dict[str, Sandbox],
        controller: _PauseResumeController,
    ) -> None:
        super().__init__(initial)
        self.controller = controller

    def get(self, key: str, default: object = None) -> object:  # type: ignore[override]
        if self.controller.is_fenced(key):
            return default
        if self.controller.stale_connect_tasks:
            current = asyncio.current_task()
            if current is not None and current in self.controller.stale_connect_tasks:
                return default
        return super().get(key, default)

    def __setitem__(self, key: str, value: Sandbox) -> None:
        if self.controller.is_fenced(key):
            current = asyncio.current_task()
            if current is not None:
                self.controller.rejected_sandboxes.setdefault(current, []).append(value)
                self.controller.schedule_task_cleanup(current)
            return
        if self.controller.stale_connect_tasks:
            current = asyncio.current_task()
            if current is not None and current in self.controller.stale_connect_tasks:
                self.controller.rejected_sandboxes.setdefault(current, []).append(value)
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

    async def _probe_sandbox_status(
        sandbox_id: str, manager: SandboxManager | None = None
    ) -> tuple[SandboxInfo, str]:
        async with _LifecycleLockGuard(pause_resume_controller.probe_locks, sandbox_id):
            expected_epoch = pause_resume_controller.lifecycle_epoch(sandbox_id)
            owned = manager is None
            mgr = await SandboxManager.create(connection_config=_borrowed_config(state)) if owned else manager
            assert mgr is not None
            try:
                info = await mgr.get_sandbox_info(sandbox_id)
            finally:
                if owned:
                    await mgr.close()
            return info, pause_resume_controller.observe_status(
                sandbox_id, info, expected_epoch=expected_epoch
            )

    async def _ensure_pending_pause_settled_for_connect(sandbox_id: str) -> None:
        info, disposition = await _probe_sandbox_status(sandbox_id)
        if disposition == "pausing":
            raise ToolError(
                f"Sandbox {sandbox_id} is currently pausing; wait for pause to finish and call sandbox_resume."
            )
        if disposition == "resuming":
            raise ToolError(
                f"Sandbox {sandbox_id} is currently resuming; wait for resume to finish before connecting."
            )
        if disposition == "paused":
            raise ToolError(
                f"Sandbox {sandbox_id} is paused; call sandbox_resume before connecting."
            )
        if disposition == "terminal":
            state_label = (getattr(getattr(info, "status", None), "state", "") or "terminal").strip()
            raise ToolError(
                f"Sandbox {sandbox_id} is in state {state_label} and cannot be connected."
            )

    async def _evict_and_retire(
        target_ids: set[str],
        *,
        evict_cached: bool = True,
        mark_pending_settled_running: bool | None = None,
        end_pause_for: str | None = None,
        end_resume_for: str | None = None,
        skip_sandboxes: tuple[Sandbox | None, ...] = (),
    ) -> None:
        evicted_items: list[Sandbox] = []
        inflight_tasks: list[asyncio.Task[Sandbox | Exception]] = []
        async with state.lock:
            for sid in target_ids:
                pause_resume_controller.retire_explicit_connects(sid)
                if evict_cached:
                    popped = dict.pop(state.sandboxes, sid, None)
                    if popped is not None:
                        evicted_items.append(popped)
                task = state.connecting.pop(sid, None)
                if task is not None:
                    pause_resume_controller.mark_stale_connect(task)
                    inflight_tasks.append(task)
                if mark_pending_settled_running is not None:
                    pause_resume_controller.mark_pause_pending(
                        sid, allow_settled_running=mark_pending_settled_running
                    )
            if end_pause_for is not None:
                pause_resume_controller.end_pause_fence(end_pause_for)
            if end_resume_for is not None:
                pause_resume_controller.end_resume_fence(end_resume_for)
        try:
            for item in evicted_items:
                if all(item is not s for s in skip_sandboxes):
                    await pause_resume_controller.close_sandbox_once(item, shield=True)
        finally:
            await pause_resume_controller.retire_connect_tasks(
                inflight_tasks,
                skip_sandboxes=(*skip_sandboxes, *evicted_items),
                shield_close=True,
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
                            func,
                            *args,
                            probe_pending=_ensure_pending_pause_settled_for_connect,
                            **kwargs,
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
        need_pending_probe = False
        async with state.lock:
            pause_resume_controller.raise_if_active_fence(sandbox_id)
            sandbox = state.sandboxes.get(sandbox_id)
            if sandbox is not None:
                return sandbox
            if sandbox_id in pause_resume_controller.pause_pending_ids:
                if not connect_if_missing:
                    pause_resume_controller.raise_if_active_fence(sandbox_id, include_pending=True)
                need_pending_probe = True

        if need_pending_probe:
            await _ensure_pending_pause_settled_for_connect(sandbox_id)

        async with state.lock:
            pause_resume_controller.raise_if_active_fence(sandbox_id, include_pending=True)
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
                task.add_done_callback(lambda t: _discard_connecting(state, sandbox_id, t))
        # Other tool calls may be waiting on the same task, so cancelling this
        # call (e.g. the client cancelled the request) must not cancel it.
        result = await asyncio.shield(task)
        if isinstance(result, Exception):
            raise result
        if task in pause_resume_controller.retired_connect_tasks or pause_resume_controller.is_fenced(sandbox_id):
            await pause_resume_controller.close_sandbox_once(result, shield=True)
            pause_resume_controller.raise_if_active_fence(sandbox_id, include_pending=True)
            raise ToolError(
                f"Sandbox {sandbox_id} underwent a pause/resume transition while connecting; retry if needed."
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
        pause_resume_controller.clear_pause_pending(sandbox.id)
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
        pause_resume_controller.clear_pause_pending(sandbox_id)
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
        info, _ = await _probe_sandbox_status(sandbox_id)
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

        Returns {"status": "pause_accepted"} by default (wait=False) while
        keeping a local pause-transition fence active until Paused/resume or
        failure, or polls until {"status": "paused"} when wait=True.
        """
        _validate_non_blank(sandbox_id, "sandbox_id")
        if not isinstance(wait, bool):
            raise ToolError("wait must be a boolean.")
        timeout_delta = _parse_positive_duration(timeout_seconds, "timeout_seconds", unit="seconds")
        poll_delta = _parse_positive_duration(poll_interval_ms, "poll_interval_ms", unit="ms")

        def _timeout_err(last_state: str) -> ToolError:
            return ToolError(
                f"Timed out after {timeout_seconds}s waiting for sandbox "
                f"{sandbox_id} to reach Paused (last state={last_state})."
            )

        async with pause_resume_controller.guard(sandbox_id):
            fence_active = False
            manager: SandboxManager | None = None
            try:
                async with state.lock:
                    cached = dict.get(state.sandboxes, sandbox_id)
                    pause_resume_controller.begin_pause_fence(sandbox_id)
                    fence_active = True
                await _evict_and_retire({sandbox_id}, evict_cached=False)

                should_evict = True
                pause_accepted = False
                pending_allow_running: bool | None = True
                try:
                    if cached is None:
                        init_manager = await SandboxManager.create(connection_config=_borrowed_config(state))
                        try:
                            await init_manager.pause_sandbox(sandbox_id)
                        finally:
                            await asyncio.shield(init_manager.close())
                    else:
                        await cached.pause()
                    pause_accepted = True
                    pending_allow_running = False
                except BaseException as exc:
                    if _is_non_mutating_pause_error(exc):
                        should_evict = False
                        pending_allow_running = None
                    elif _is_not_found_error(exc):
                        pending_allow_running = None
                    else:
                        pending_allow_running = True
                    raise
                finally:
                    if not should_evict:
                        fence_active = False
                        async with state.lock:
                            pause_resume_controller.end_pause_fence(sandbox_id)
                    else:
                        release_now = not (pause_accepted and wait)
                        if release_now:
                            fence_active = False
                        await _evict_and_retire(
                            {sandbox_id},
                            mark_pending_settled_running=pending_allow_running,
                            end_pause_for=sandbox_id if release_now else None,
                        )

                if not wait:
                    return StatusResponse(status="pause_accepted")

                loop = asyncio.get_running_loop()
                deadline = loop.time() + timeout_delta.total_seconds()
                poll_seconds = poll_delta.total_seconds()
                last_state = "unknown"
                remaining = deadline - loop.time()
                if remaining <= 0:
                    raise _timeout_err(last_state)
                try:
                    manager = await asyncio.wait_for(
                        SandboxManager.create(connection_config=_borrowed_config(state)),
                        timeout=remaining,
                    )
                except (asyncio.TimeoutError, TimeoutError) as exc:
                    raise _timeout_err(last_state) from exc
                saw_non_running = False
                while True:
                    remaining = deadline - loop.time()
                    if remaining <= 0:
                        raise _timeout_err(last_state)
                    try:
                        info, _ = await asyncio.wait_for(
                            _probe_sandbox_status(sandbox_id, manager), timeout=remaining
                        )
                    except (asyncio.TimeoutError, TimeoutError) as exc:
                        raise _timeout_err(last_state) from exc
                    state_str = (info.status.state or "").strip()
                    state_upper = state_str.upper()
                    reason_str = (info.status.reason or "").strip()
                    last_state = state_str or "unknown"
                    detail = f": {info.status.message}" if info.status.message else ""
                    if state_upper == "PAUSED":
                        return StatusResponse(status="paused")
                    if _is_pause_failed_reason(reason_str) or state_upper in (
                        "FAILED", "TERMINATED", "COMPLETED", "STOPPING"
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
                        raise _timeout_err(last_state)
                    await asyncio.sleep(min(poll_seconds, remaining))
            finally:
                try:
                    if fence_active:
                        fence_active = False
                        await _evict_and_retire({sandbox_id}, end_pause_for=sandbox_id)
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
        """Resume a paused sandbox, hiding stale cached clients throughout, and register a fresh client."""
        _validate_non_blank(sandbox_id, "sandbox_id")
        if not isinstance(skip_health_check, bool):
            raise ToolError("skip_health_check must be a boolean.")
        resume_timeout_delta = _parse_positive_duration(
            resume_timeout_seconds, "resume_timeout_seconds", unit="seconds"
        )
        polling_interval_delta = _parse_positive_duration(
            health_check_polling_interval_ms, "health_check_polling_interval_ms", unit="ms"
        )

        async with pause_resume_controller.guard(sandbox_id):
            pause_resume_controller.begin_resume_fence(sandbox_id)
            resume_fence_active = True
            sandbox: Sandbox | None = None
            registered = False
            previous: Sandbox | None = None
            stale_alias: Sandbox | None = None
            post_inflight: list[asyncio.Task[Sandbox | Exception]] = []
            preserve_pending_on_incomplete = True
            resume_rejected = False
            had_strict_pause_pending = (
                sandbox_id in pause_resume_controller.pause_pending_ids
                and sandbox_id not in pause_resume_controller.pause_saw_non_running
            )
            try:
                await _evict_and_retire({sandbox_id})
                loop = asyncio.get_running_loop()
                deadline = loop.time() + resume_timeout_delta.total_seconds()
                last_state = "unknown"

                def _resume_err() -> ToolError:
                    msg = (
                        f"Sandbox {sandbox_id} transitioned back to Paused before resume completed."
                        if last_state.upper() == "PAUSED"
                        else f"Sandbox {sandbox_id} did not reach Running after resume (state={last_state})."
                    )
                    return ToolError(msg)

                if (remaining := deadline - loop.time()) <= 0:
                    raise _resume_err()
                try:
                    sandbox = await asyncio.wait_for(
                        Sandbox.resume(
                            sandbox_id,
                            connection_config=_borrowed_config(state),
                            resume_timeout=resume_timeout_delta,
                            health_check_polling_interval=polling_interval_delta,
                            skip_health_check=skip_health_check,
                        ),
                        timeout=remaining,
                    )
                except (asyncio.TimeoutError, TimeoutError) as exc:
                    raise _resume_err() from exc

                while True:
                    if (remaining := deadline - loop.time()) <= 0:
                        raise _resume_err()
                    try:
                        info = await asyncio.wait_for(sandbox.get_info(), timeout=remaining)
                    except (asyncio.TimeoutError, TimeoutError) as exc:
                        raise _resume_err() from exc
                    if loop.time() >= deadline:
                        raise _resume_err()
                    resumed_state = (getattr(getattr(info, "status", None), "state", "") or "").strip()
                    resumed_upper = resumed_state.upper()
                    last_state = resumed_state or last_state
                    if resumed_upper in ("", "RUNNING"):
                        break
                    if resumed_upper not in ("PAUSED", "PENDING", "RESUMING") or (
                        remaining := deadline - loop.time()
                    ) <= 0:
                        raise _resume_err()
                    await asyncio.sleep(min(polling_interval_delta.total_seconds(), remaining))
                async with state.lock:
                    for sid in {sandbox_id, sandbox.id}:
                        pause_resume_controller.retire_explicit_connects(sid)
                        pause_resume_controller.clear_pause_pending(sid)
                        task = state.connecting.pop(sid, None)
                        if task is not None:
                            pause_resume_controller.mark_stale_connect(task)
                            post_inflight.append(task)
                    if sandbox.id != sandbox_id:
                        stale_alias = dict.pop(state.sandboxes, sandbox_id, None)
                    previous = dict.pop(state.sandboxes, sandbox.id, None)
                    dict.__setitem__(state.sandboxes, sandbox.id, sandbox)
                    pause_resume_controller.end_resume_fence(sandbox_id)
                    resume_fence_active = False
                    registered = True
            except BaseException as exc:
                if _is_not_found_error(exc):
                    preserve_pending_on_incomplete = False
                resume_rejected = had_strict_pause_pending and sandbox is None and _is_conflict_error(exc)
                if not registered and sandbox is not None:
                    await pause_resume_controller.close_sandbox_once(sandbox, shield=True)
                raise
            finally:
                if resume_fence_active:
                    resume_fence_active = False
                    target_ids = {sandbox_id, sandbox.id} if sandbox is not None else {sandbox_id}
                    await _evict_and_retire(
                        target_ids,
                        evict_cached=False,
                        mark_pending_settled_running=(
                            not resume_rejected if preserve_pending_on_incomplete else None
                        ),
                        end_resume_for=sandbox_id,
                        skip_sandboxes=(sandbox,),
                    )

            try:
                if stale_alias is not sandbox:
                    await pause_resume_controller.close_sandbox_once(stale_alias, shield=True)
            finally:
                try:
                    if previous is not sandbox:
                        await pause_resume_controller.close_sandbox_once(previous, shield=True)
                finally:
                    await pause_resume_controller.retire_connect_tasks(
                        post_inflight, skip_sandboxes=(sandbox,), shield_close=True
                    )
            assert sandbox is not None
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
