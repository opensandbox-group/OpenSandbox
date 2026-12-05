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
    killing: dict[str, int] = field(default_factory=dict)
    killed_at: dict[str, int] = field(default_factory=dict)
    _seq: int = 0
    _active_id_seqs: dict[str, dict[int, int]] = field(default_factory=dict)
    _active_create_seqs: dict[int, int] = field(default_factory=dict)

    def _is_fenced_unlocked(self, sandbox_id: str, start_seq: int) -> bool:
        return (
            self.killing.get(sandbox_id, 0) > 0
            or self.killed_at.get(sandbox_id, 0) > start_seq
        )

    def _cleanup_fence_unlocked(self) -> None:
        min_create_seq = (
            min(self._active_create_seqs) if self._active_create_seqs else None
        )
        stale_ids = [
            sid
            for sid, killed_seq in self.killed_at.items()
            if sid not in self.killing
            and (min_create_seq is None or killed_seq <= min_create_seq)
            and (
                sid not in self._active_id_seqs
                or killed_seq <= min(self._active_id_seqs[sid])
            )
        ]
        for sid in stale_ids:
            self.killed_at.pop(sid, None)

    def _begin_id_op_unlocked(self, sandbox_id: str) -> int:
        seq = self._seq
        bucket = self._active_id_seqs.setdefault(sandbox_id, {})
        bucket[seq] = bucket.get(seq, 0) + 1
        return seq

    def _finish_id_op_unlocked(self, sandbox_id: str, start_seq: int) -> None:
        bucket = self._active_id_seqs.get(sandbox_id)
        if bucket is not None:
            remaining = bucket.get(start_seq, 0) - 1
            if remaining > 0:
                bucket[start_seq] = remaining
            else:
                bucket.pop(start_seq, None)
            if not bucket:
                self._active_id_seqs.pop(sandbox_id, None)
        self._cleanup_fence_unlocked()

    async def finish_id_op(self, sandbox_id: str, start_seq: int) -> None:
        async with self.lock:
            self._finish_id_op_unlocked(sandbox_id, start_seq)

    async def begin_create_op(self) -> int:
        async with self.lock:
            seq = self._seq
            self._active_create_seqs[seq] = (
                self._active_create_seqs.get(seq, 0) + 1
            )
            return seq

    async def finish_create_op(self, start_seq: int) -> None:
        async with self.lock:
            remaining = self._active_create_seqs.get(start_seq, 0) - 1
            if remaining > 0:
                self._active_create_seqs[start_seq] = remaining
            else:
                self._active_create_seqs.pop(start_seq, None)
            self._cleanup_fence_unlocked()

    def _promote_create_op_unlocked(
        self, start_seq: int, sandbox_id: str
    ) -> None:
        remaining = self._active_create_seqs.get(start_seq, 0) - 1
        if remaining > 0:
            self._active_create_seqs[start_seq] = remaining
        else:
            self._active_create_seqs.pop(start_seq, None)
        bucket = self._active_id_seqs.setdefault(sandbox_id, {})
        bucket[start_seq] = bucket.get(start_seq, 0) + 1
        self._cleanup_fence_unlocked()

    async def is_fenced(self, sandbox_id: str, start_seq: int) -> bool:
        async with self.lock:
            return self._is_fenced_unlocked(sandbox_id, start_seq)

    async def check_fenced_and_evict(
        self, sandbox_id: str, sandbox: Sandbox, start_seq: int
    ) -> tuple[bool, Sandbox | None]:
        async with self.lock:
            if not self._is_fenced_unlocked(sandbox_id, start_seq):
                return False, None
            evicted = None
            if self.sandboxes.get(sandbox_id) is sandbox:
                evicted = self.sandboxes.pop(sandbox_id)
            return True, evicted

    def _try_register_unlocked(
        self, sandbox_id: str, sandbox: Sandbox, start_seq: int
    ) -> tuple[bool, Sandbox | None]:
        if self._is_fenced_unlocked(sandbox_id, start_seq) or (
            sandbox.id != sandbox_id
            and self._is_fenced_unlocked(sandbox.id, start_seq)
        ):
            return False, sandbox
        previous = self.sandboxes.get(sandbox.id)
        self.sandboxes[sandbox.id] = sandbox
        if previous is not None and previous is not sandbox:
            return True, previous
        return True, None

    async def try_register(
        self, sandbox_id: str, sandbox: Sandbox, start_seq: int
    ) -> tuple[bool, Sandbox | None]:
        async with self.lock:
            return self._try_register_unlocked(sandbox_id, sandbox, start_seq)

    async def begin_kill(self, sandbox_id: str) -> Sandbox | None:
        async with self.lock:
            self._seq += 1
            self.killing[sandbox_id] = self.killing.get(sandbox_id, 0) + 1
            self.killed_at[sandbox_id] = self._seq
            self.connecting.pop(sandbox_id, None)
            return self.sandboxes.pop(sandbox_id, None)

    async def end_kill(self, sandbox_id: str) -> None:
        async with self.lock:
            self._seq += 1
            self.killed_at[sandbox_id] = self._seq
            remaining = self.killing.get(sandbox_id, 0) - 1
            if remaining > 0:
                self.killing[sandbox_id] = remaining
            else:
                self.killing.pop(sandbox_id, None)
            self._cleanup_fence_unlocked()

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


async def _report_progress_best_effort(
    ctx: Context[None, None] | None,
    *,
    progress: float,
    total: float,
    message: str,
) -> None:
    if ctx is None:
        return
    try:
        await ctx.report_progress(progress=progress, total=total, message=message)
    except Exception:
        return


class StatusResponse(BaseModel):
    status: str = Field(description="Operation status string.")

class DirectoryEntryInput(BaseModel):
    path: str = Field(description="Directory path.")
    mode: int = Field(default=755, description="Unix permissions for the directory.")
    owner: str | None = Field(default=None, description="Owner name or decimal UID string on Unix.")
    group: str | None = Field(default=None, description="Group name or decimal GID string on Unix.")

class SandboxInfoResponse(BaseModel):
    sandbox_id: str = Field(description="Sandbox identifier.")
    info: SandboxInfo | None = Field(
        default=None, description="Sandbox info payload."
    )
    warning: str | None = Field(
        default=None,
        description=(
            "Warning message when post-creation metadata retrieval failed after "
            "the sandbox was already provisioned and registered locally."
        ),
    )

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

    async def _connect_and_register(
        sandbox_id: str,
        start_seq: int,
        *,
        connect_timeout: timedelta | None = None,
        health_check_polling_interval: timedelta | None = None,
        skip_health_check: bool | None = None,
    ) -> Sandbox | Exception:
        # A failure is returned, not raised: once every caller is cancelled,
        # asyncio.shield (Python 3.14+) reports a failed task to the loop
        # exception handler, although nobody waits for it any more.
        try:
            if (
                connect_timeout is None
                and health_check_polling_interval is None
                and skip_health_check is None
            ):
                sandbox = await Sandbox.connect(
                    sandbox_id, connection_config=_borrowed_config(state)
                )
            else:
                sandbox = await Sandbox.connect(
                    sandbox_id,
                    connection_config=_borrowed_config(state),
                    connect_timeout=(
                        connect_timeout
                        if connect_timeout is not None
                        else timedelta(seconds=30)
                    ),
                    health_check_polling_interval=(
                        health_check_polling_interval
                        if health_check_polling_interval is not None
                        else timedelta(milliseconds=200)
                    ),
                    skip_health_check=bool(skip_health_check),
                )
        except Exception as exc:
            await state.finish_id_op(sandbox_id, start_seq)
            return exc
        except BaseException:
            await state.finish_id_op(sandbox_id, start_seq)
            raise

        try:
            accepted, stale_or_replaced = await state.try_register(
                sandbox_id, sandbox, start_seq
            )
        finally:
            await state.finish_id_op(sandbox_id, start_seq)

        if stale_or_replaced is not None:
            await stale_or_replaced.close()
        if not accepted:
            return ToolError(
                f"Sandbox {sandbox_id} was terminated while connecting."
            )
        return sandbox

    def _spawn_default_connect_locked(
        sandbox_id: str,
    ) -> asyncio.Task[Sandbox | Exception]:
        start_seq = state._begin_id_op_unlocked(sandbox_id)
        task = asyncio.ensure_future(
            _connect_and_register(sandbox_id, start_seq)
        )
        state.connecting[sandbox_id] = task
        task.add_done_callback(
            lambda t: _discard_connecting(state, sandbox_id, t)
        )
        return task

    async def _get_or_connect_sandbox(
        sandbox_id: str,
        *,
        connect_if_missing: bool,
    ) -> Sandbox:
        # Lock held only for lookup + in-flight dedup; the connect itself
        # runs outside the lock so a slow connect can't stall unrelated
        # tool calls. Same-id connects still coalesce onto one task.
        async with state.lock:
            if state.killing.get(sandbox_id, 0) > 0:
                raise ToolError(f"Sandbox {sandbox_id} is being terminated.")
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
                task = _spawn_default_connect_locked(sandbox_id)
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
                info: Sandbox info payload from the SDK (or None if post-create
                    info retrieval failed; see warning).
                warning: Present when the sandbox was created and registered
                    locally, but fetching initial sandbox info failed.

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
        await _report_progress_best_effort(
            ctx, progress=0.1, total=1.0, message="Validating input"
        )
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
        try:
            timeout_delta = timedelta(seconds=timeout_seconds)
            ready_timeout_delta = timedelta(seconds=ready_timeout_seconds)
            polling_interval_delta = timedelta(
                milliseconds=health_check_polling_interval_ms
            )
        except (OverflowError, ValueError) as exc:
            raise ToolError(f"Invalid sandbox duration parameter: {exc}") from exc
        image_spec = SandboxImageSpec(image=image, auth=image_auth)
        await _report_progress_best_effort(
            ctx, progress=0.3, total=1.0, message="Creating sandbox"
        )
        create_seq = await state.begin_create_op()
        tracked_sandbox_id: str | None = None
        unregistered_sandbox: Sandbox | None = None
        try:
            sandbox = await Sandbox.create(
                image_spec,
                timeout=timeout_delta,
                ready_timeout=ready_timeout_delta,
                env=env,
                metadata=metadata,
                resource=resource,
                network_policy=network_policy,
                extensions=extensions,
                entrypoint=entrypoint,
                health_check_polling_interval=polling_interval_delta,
                skip_health_check=skip_health_check,
                connection_config=_borrowed_config(state),
            )
            unregistered_sandbox = sandbox
            async with state.lock:
                state._promote_create_op_unlocked(create_seq, sandbox.id)
                tracked_sandbox_id = sandbox.id
                accepted, stale_or_replaced = state._try_register_unlocked(
                    sandbox.id, sandbox, create_seq
                )
                unregistered_sandbox = None
            if stale_or_replaced is not None:
                await stale_or_replaced.close()
            if not accepted:
                raise ToolError(
                    f"Sandbox {sandbox.id} was terminated during creation."
                )
            await _report_progress_best_effort(
                ctx, progress=0.8, total=1.0, message="Fetching sandbox info"
            )
            try:
                info = await sandbox.get_info()
            except Exception as exc:
                fenced, evicted = await state.check_fenced_and_evict(
                    sandbox.id, sandbox, create_seq
                )
                if evicted is not None:
                    await evicted.close()
                if fenced:
                    raise ToolError(
                        f"Sandbox {sandbox.id} was terminated during creation."
                    ) from exc
                warning = (
                    f"Sandbox {sandbox.id} was created and registered locally, "
                    f"but fetching sandbox info failed: {exc}"
                )
                await _report_progress_best_effort(
                    ctx, progress=1.0, total=1.0, message="Done"
                )
                fenced, evicted = await state.check_fenced_and_evict(
                    sandbox.id, sandbox, create_seq
                )
                if evicted is not None:
                    await evicted.close()
                if fenced:
                    raise ToolError(
                        f"Sandbox {sandbox.id} was terminated during creation."
                    ) from exc
                return SandboxInfoResponse(
                    sandbox_id=sandbox.id,
                    info=None,
                    warning=warning,
                )
            fenced, evicted = await state.check_fenced_and_evict(
                sandbox.id, sandbox, create_seq
            )
            if evicted is not None:
                await evicted.close()
            if fenced:
                raise ToolError(
                    f"Sandbox {sandbox.id} was terminated during creation."
                )
            await _report_progress_best_effort(
                ctx, progress=1.0, total=1.0, message="Done"
            )
            fenced, evicted = await state.check_fenced_and_evict(
                sandbox.id, sandbox, create_seq
            )
            if evicted is not None:
                await evicted.close()
            if fenced:
                raise ToolError(
                    f"Sandbox {sandbox.id} was terminated during creation."
                )
            return SandboxInfoResponse(sandbox_id=sandbox.id, info=info)
        finally:
            if unregistered_sandbox is not None:
                await unregistered_sandbox.close()
            if tracked_sandbox_id is not None:
                await state.finish_id_op(tracked_sandbox_id, create_seq)
            else:
                await state.finish_create_op(create_seq)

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
        uses_default_connect = (
            connect_timeout_seconds == 30
            and health_check_polling_interval_ms == 200
            and not skip_health_check
        )
        connect_timeout: timedelta | None = None
        health_check_polling_interval: timedelta | None = None
        if not uses_default_connect:
            try:
                connect_timeout = timedelta(seconds=connect_timeout_seconds)
                health_check_polling_interval = timedelta(
                    milliseconds=health_check_polling_interval_ms
                )
            except (OverflowError, ValueError) as exc:
                raise ToolError(
                    f"Invalid connection duration parameter: {exc}"
                ) from exc
        task: asyncio.Task[Sandbox | Exception] | None = None
        custom_connect_seq: int | None = None
        custom_connect_unreleased = False
        async with state.lock:
            if state.killing.get(sandbox_id, 0) > 0:
                raise ToolError(f"Sandbox {sandbox_id} is being terminated.")
            call_seq = state._begin_id_op_unlocked(sandbox_id)
            if uses_default_connect:
                task = state.connecting.get(sandbox_id)
                if task is None:
                    task = _spawn_default_connect_locked(sandbox_id)
            else:
                custom_connect_seq = state._begin_id_op_unlocked(sandbox_id)
                custom_connect_unreleased = True
        try:
            if task is not None:
                result = await asyncio.shield(task)
            else:
                assert custom_connect_seq is not None
                custom_connect_unreleased = False
                result = await _connect_and_register(
                    sandbox_id,
                    custom_connect_seq,
                    connect_timeout=connect_timeout,
                    health_check_polling_interval=health_check_polling_interval,
                    skip_health_check=skip_health_check,
                )
            if isinstance(result, Exception):
                raise result
            info = await result.get_info()
            if await state.is_fenced(sandbox_id, call_seq):
                raise ToolError(
                    f"Sandbox {sandbox_id} was terminated while connecting."
                )
            return SandboxInfoResponse(sandbox_id=result.id, info=info)
        finally:
            if custom_connect_unreleased and custom_connect_seq is not None:
                await state.finish_id_op(sandbox_id, custom_connect_seq)
            await state.finish_id_op(sandbox_id, call_seq)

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
        sandbox = await state.begin_kill(sandbox_id)
        try:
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
        finally:
            await state.end_kill(sandbox_id)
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
