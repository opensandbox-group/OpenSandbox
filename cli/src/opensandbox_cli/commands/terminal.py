# Copyright 2026 The OpenSandbox Authors.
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

"""Interactive terminal into a sandbox over the execd PTY WebSocket.

Frame protocol is defined in components/execd/PTY.md.
"""

from __future__ import annotations

import asyncio
import json
import os
import signal
import sys
from collections.abc import AsyncIterator, Awaitable, Callable, Iterator
from contextlib import contextmanager
from datetime import timedelta
from typing import IO, Protocol

import click
import httpx
import websockets
from opensandbox.constants import DEFAULT_EXECD_PORT

from opensandbox_cli.client import ClientContext
from opensandbox_cli.utils import handle_errors

# Binary WebSocket frame type bytes, mirroring execd pkg/web/model.
BIN_STDIN = 0x00
BIN_STDOUT = 0x01
BIN_STDERR = 0x02
BIN_REPLAY = 0x03

PTY_HEARTBEAT_INTERVAL = 10.0
PTY_HEARTBEAT_TIMEOUT = 20.0
PTY_CLOSE_TIMEOUT = 2.0
PTY_TEARDOWN_TIMEOUT = 2.0

ReadFn = Callable[[], Awaitable[bytes]]
WriteFn = Callable[[bytes], None]
SizeFn = Callable[[], tuple[int, int]]


class _TerminalHeartbeatTimeout(Exception):
    """The WebSocket opened, but the remote PTY stopped responding."""


class WSDuplex(Protocol):
    """Minimal WebSocket surface used by the relay loop."""

    def send(self, message: bytes | str, /) -> Awaitable[None]: ...

    def __aiter__(self) -> AsyncIterator[bytes | str]: ...


def _ws_scheme(protocol: str) -> str:
    return "wss" if protocol == "https" else "ws"


def _execd_bases(endpoint: str, protocol: str) -> tuple[str, str]:
    """Build the execd HTTP and WebSocket base URLs.

    The endpoint is usually ``host:port`` or ``host/proxy/path``; an explicit
    ``http://`` or ``https://`` scheme on it takes precedence over ``protocol``.
    """
    base = endpoint.strip().rstrip("/")
    for scheme in ("http", "https"):
        prefix = f"{scheme}://"
        if base[: len(prefix)].lower() == prefix:
            protocol, base = scheme, base[len(prefix):]
            break
    return f"{protocol}://{base}", f"{_ws_scheme(protocol)}://{base}"


def _create_pty_session(
    base_url: str,
    headers: dict[str, str],
    *,
    workdir: str | None,
    timeout: timedelta,
) -> str:
    body: dict[str, str] = {}
    if workdir:
        body["cwd"] = workdir
    try:
        response = httpx.post(
            f"{base_url}/pty",
            headers=headers,
            json=body,
            timeout=timeout.total_seconds(),
        )
    except httpx.HTTPError as exc:
        raise click.ClickException(f"Could not reach the sandbox execd: {exc}") from exc
    if response.status_code != 201:
        detail = response.text.strip() or response.reason_phrase
        raise click.ClickException(
            f"Creating a PTY session failed with HTTP {response.status_code}: {detail}"
        )
    try:
        payload = response.json()
    except ValueError as exc:
        raise click.ClickException(
            f"The execd PTY response was not valid JSON: {exc}"
        ) from exc
    session_id = payload.get("session_id") if isinstance(payload, dict) else None
    if not session_id:
        raise click.ClickException("The execd response did not include a session_id.")
    return str(session_id)


def _delete_pty_session(
    base_url: str, headers: dict[str, str], session_id: str, *, timeout: timedelta
) -> None:
    """Best-effort teardown of a finished PTY session; errors are ignored."""
    try:
        httpx.delete(
            f"{base_url}/pty/{session_id}",
            headers=headers,
            timeout=min(timeout.total_seconds(), PTY_TEARDOWN_TIMEOUT),
        )
    except httpx.HTTPError:
        pass


@contextmanager
def _raw_mode(fd: int) -> Iterator[None]:
    import termios
    import tty

    old = termios.tcgetattr(fd)
    tty.setraw(fd)
    try:
        yield
    finally:
        termios.tcsetattr(fd, termios.TCSADRAIN, old)


def _make_stdin_reader(fd: int) -> ReadFn:
    """Build a cancellable stdin read driven by event-loop readability.

    A blocking ``os.read`` in the default executor cannot be cancelled and
    stalls event-loop shutdown until a key arrives.
    """

    async def stdin_read() -> bytes:
        loop = asyncio.get_running_loop()
        future: asyncio.Future[bytes] = loop.create_future()

        def _on_readable() -> None:
            if future.done():
                return
            try:
                future.set_result(os.read(fd, 4096))
            except BlockingIOError:
                return  # Spurious wakeup; stay registered.
            except OSError:
                future.set_result(b"")  # EOF or hang-up.

        loop.add_reader(fd, _on_readable)
        try:
            return await future
        finally:
            loop.remove_reader(fd)

    return stdin_read


def _posix_tty_io() -> tuple[ReadFn, WriteFn, SizeFn, int]:
    """Build TTY stdin/stdout/size hooks plus the stdin fd for raw mode."""
    stdin_fd = sys.stdin.fileno()
    stdout: IO[bytes] = sys.stdout.buffer
    stdin_read = _make_stdin_reader(stdin_fd)

    def stdout_write(data: bytes) -> None:
        stdout.write(data)
        stdout.flush()

    def get_size() -> tuple[int, int]:
        size = os.get_terminal_size(stdin_fd)
        return size.columns, size.lines

    return stdin_read, stdout_write, get_size, stdin_fd


class _LocalDisconnect(Exception):
    """The user requested an immediate disconnect at the start of a line."""


async def _read_stdin(stdin_read: ReadFn, pending: asyncio.Queue[bytes]) -> None:
    """Parse escapes independently of WebSocket backpressure, even across reads."""
    line_start = True
    escaped = False
    while data := await stdin_read():
        output = bytearray()
        for byte in data:
            if escaped:
                escaped = False
                if byte == ord("."):
                    # Disconnect immediately without sending this partial chunk.
                    raise _LocalDisconnect
                if byte != ord("~"):
                    output.append(ord("~"))
            elif line_start and byte == ord("~"):
                escaped = True
                continue
            output.append(byte)
            line_start = byte in b"\r\n"
        if output:
            pending.put_nowait(bytes(output))
    if escaped:
        pending.put_nowait(b"~")


async def stream_pty(
    ws: WSDuplex,
    *,
    stdin_read: ReadFn,
    stdout_write: WriteFn,
    error_write: WriteFn | None = None,
    send_lock: asyncio.Lock | None = None,
) -> tuple[int | None, list[str]]:
    """Relay frames; the exit code is ``None`` without an ``exit`` frame."""
    exit_code: int | None = None
    errors: list[str] = []
    loop = asyncio.get_running_loop()
    last_activity = loop.time()
    shared_send_lock = send_lock if send_lock is not None else asyncio.Lock()

    # Bound queued chunks (often one keystroke each). Never block the
    # escape parser on a full queue or silently drop pasted input.
    pending: asyncio.Queue[bytes] = asyncio.Queue(maxsize=1024)

    async def send_stdin() -> None:
        try:
            while True:
                data = await pending.get()
                async with shared_send_lock:
                    await ws.send(bytes([BIN_STDIN]) + data)
        except websockets.ConnectionClosed:
            return

    async def send_heartbeats() -> None:
        # Transport pongs may come from a proxy rather than from execd.
        while True:
            await asyncio.sleep(PTY_HEARTBEAT_INTERVAL)
            try:
                async with shared_send_lock:
                    await ws.send('{"type":"ping"}')
            except websockets.ConnectionClosed:
                return  # The reader can still drain frames buffered before close.

    async def check_liveness() -> None:
        # A blocked outgoing write must not mask fresh incoming output.
        idle_limit = PTY_HEARTBEAT_INTERVAL + PTY_HEARTBEAT_TIMEOUT
        while True:
            remaining = idle_limit - (loop.time() - last_activity)
            if remaining <= 0:
                raise _TerminalHeartbeatTimeout
            await asyncio.sleep(remaining)

    async def read_ws() -> None:
        nonlocal exit_code, last_activity
        try:
            async for message in ws:
                if isinstance(message, bytes) and message:
                    kind, payload = message[0], message[1:]
                    if kind == BIN_REPLAY:
                        if len(payload) <= 8:
                            continue
                        payload = payload[8:]
                    if payload and kind in (BIN_STDOUT, BIN_STDERR, BIN_REPLAY):
                        last_activity = loop.time()
                        stdout_write(payload)
                elif isinstance(message, str):
                    try:
                        frame = json.loads(message)
                    except json.JSONDecodeError:
                        continue
                    if not isinstance(frame, dict):
                        continue
                    frame_type = frame.get("type")
                    if frame_type == "pong" or (
                        frame_type == "connected"
                        and frame.get("mode") in ("pty", "pipe")
                        and frame.get("role") in ("holder", "viewer")
                    ):
                        last_activity = loop.time()
                    if frame_type == "exit":
                        try:
                            exit_code = int(frame.get("exit_code") or 0)
                        except (TypeError, ValueError):
                            exit_code = 1
                        return
                    if frame_type == "error":
                        err_msg = str(frame.get("error") or "unknown error")
                        errors.append(err_msg)
                        if error_write is not None:
                            # The terminal is in raw mode: CRLF, not LF.
                            error_write(err_msg.encode() + b"\r\n")
        except websockets.ConnectionClosed:
            # Abnormal close (e.g. execd START_FAILED): keep collected state.
            pass

    stdin_task = asyncio.create_task(_read_stdin(stdin_read, pending))
    sender_task = asyncio.create_task(send_stdin())
    read_task = asyncio.create_task(read_ws())
    heartbeat_task = asyncio.create_task(send_heartbeats())
    watchdog_task = asyncio.create_task(check_liveness())
    tasks = (stdin_task, sender_task, read_task, heartbeat_task, watchdog_task)
    try:
        # EOF only ends input. Keep draining remote output until exit or timeout.
        active = set(tasks)
        while True:
            done, active = await asyncio.wait(
                active, return_when=asyncio.FIRST_COMPLETED
            )
            if read_task in done:
                # Remote completion takes precedence over simultaneous input errors.
                read_task.result()
                break
            for task in done:
                task.result()
    finally:
        for task in tasks:
            task.cancel()
        await asyncio.gather(*tasks, return_exceptions=True)
    return exit_code, errors


async def _connect_and_stream(
    ws_url: str,
    headers: dict[str, str],
    *,
    stdin_read: ReadFn,
    stdout_write: WriteFn,
    get_size: SizeFn,
    error_write: WriteFn | None = None,
    on_connected: Callable[[], None] | None = None,
) -> tuple[int | None, list[str]]:
    """Connect to the PTY WebSocket, drive the relay loop, handle resize."""
    async with websockets.connect(
        ws_url, additional_headers=headers or None, close_timeout=PTY_CLOSE_TIMEOUT
    ) as ws:
        if on_connected is not None:
            on_connected()
        # websockets forbids concurrent sends: stdin and resize frames share
        # one lock.
        send_lock = asyncio.Lock()

        async def send_frame(frame: str) -> None:
            try:
                async with send_lock:
                    await ws.send(frame)
            except websockets.ConnectionClosed:
                pass

        async def send_resize() -> None:
            try:
                cols, rows = get_size()
            except OSError:
                return
            await send_frame(json.dumps({"type": "resize", "cols": cols, "rows": rows}))

        # Even the initial resize can stall. Coalesce subsequent resizes.
        # Resizing is best effort: a failed resize can leave the old PTY size,
        # but should not interrupt the shell. The reader handles socket closure.
        resized = asyncio.Event()

        async def resize_loop() -> None:
            while True:
                resized.clear()
                await send_resize()
                await resized.wait()

        resize_task = asyncio.create_task(resize_loop())
        loop = asyncio.get_running_loop()
        has_winch = hasattr(signal, "SIGWINCH")
        if has_winch:
            try:
                loop.add_signal_handler(signal.SIGWINCH, resized.set)
            except NotImplementedError:  # pragma: no cover - platform guard
                has_winch = False
        try:
            return await stream_pty(
                ws,
                stdin_read=stdin_read,
                stdout_write=stdout_write,
                error_write=error_write,
                send_lock=send_lock,
            )
        except (_LocalDisconnect, _TerminalHeartbeatTimeout, asyncio.QueueFull):
            # Do not wait for a close handshake on an unresponsive peer.
            ws.transport.abort()
            raise
        finally:
            resize_task.cancel()
            await asyncio.gather(resize_task, return_exceptions=True)
            if has_winch:
                loop.remove_signal_handler(signal.SIGWINCH)


def _require_posix_tty() -> None:
    if os.name != "posix":
        raise click.ClickException(
            "osb terminal is only supported on Unix, macOS, and Linux."
        )
    if not sys.stdin.isatty() or not sys.stdout.isatty():
        raise click.ClickException("osb terminal requires an interactive TTY.")


@click.command(
    "terminal",
    help="Open an interactive terminal into a sandbox via the execd PTY.",
    epilog=(
        "The shell runs inside the sandbox; exit it (or press Ctrl-D) to leave. "
        "The remote exit code becomes this command's exit code. "
        "At the start of a line, type ~. to disconnect locally or ~~ to send a literal ~."
    ),
)
@click.argument("sandbox_id")
@click.option("-w", "--workdir", default=None, help="Initial working directory.")
@click.pass_obj
@handle_errors
def terminal(
    obj: ClientContext,
    sandbox_id: str,
    workdir: str | None,
) -> None:
    """Open an interactive terminal into a sandbox."""
    _require_posix_tty()

    sandbox = obj.connect_sandbox(sandbox_id)
    try:
        endpoint = sandbox.get_endpoint(DEFAULT_EXECD_PORT)
    finally:
        sandbox.close()

    headers = endpoint.build_request_headers(obj.connection_config)
    http_base, ws_url = _execd_bases(
        endpoint.endpoint, obj.connection_config.protocol
    )

    timeout = timedelta(seconds=obj.resolved_config.get("request_timeout", 30))
    session_id = _create_pty_session(
        http_base, headers, workdir=workdir, timeout=timeout
    )

    stdin_read, stdout_write, get_size, stdin_fd = _posix_tty_io()

    def report_error(data: bytes) -> None:
        # CRLF: the terminal is in raw mode, a bare LF does not return carriage.
        sys.stderr.buffer.write(data)
        sys.stderr.buffer.flush()

    exit_code: int | None = None
    errors: list[str] = []
    teardown = False
    connected = False
    connection_error = "Terminal connection lost."

    def mark_connected() -> None:
        nonlocal connected
        connected = True

    try:
        with _raw_mode(stdin_fd):
            exit_code, errors = asyncio.run(
                _connect_and_stream(
                    f"{ws_url}/pty/{session_id}/ws",
                    headers,
                    stdin_read=stdin_read,
                    stdout_write=stdout_write,
                    get_size=get_size,
                    error_write=report_error,
                    on_connected=mark_connected,
                )
            )
        teardown = exit_code is not None or bool(errors)
    except _LocalDisconnect:
        click.echo(f"Disconnected locally. PTY session kept: {session_id}", err=True)
        return
    except asyncio.QueueFull:
        connection_error = "Terminal input buffer full."
    except _TerminalHeartbeatTimeout:
        connection_error = "Terminal connection timed out waiting for the sandbox."
    except websockets.InvalidStatus as exc:
        raise click.ClickException(
            f"The execd refused the terminal connection: {exc}"
        ) from exc
    except (OSError, websockets.WebSocketException) as exc:
        raise click.ClickException(f"Terminal connection failed: {exc}") from exc
    finally:
        # Tear down on clean exit, reported failure, or a never-opened socket;
        # keep the session only when a live shell lost its connection.
        if teardown or not connected:
            _delete_pty_session(http_base, headers, session_id, timeout=timeout)

    if exit_code is None:
        if errors:
            raise click.ClickException("Shell startup failed: " + "; ".join(errors))
        sys.stderr.write(
            "Warning: the terminal connection closed before the shell exited.\n"
            f"The PTY session was kept on the sandbox: {session_id}\n"
            f"  status: GET    {http_base}/pty/{session_id}\n"
            f"  remove: DELETE {http_base}/pty/{session_id}\n"
        )
        sys.stderr.flush()
        raise click.ClickException(connection_error)
    sys.exit(exit_code)
