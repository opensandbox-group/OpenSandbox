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
"""OSEP-0024 idle-pause/wake SDK contract (fsb integration env).

The full profile behavior — multi-round auto-pause/wake, the
wakeOnAccess=false invariant, and pause suppression while Redis is down or
flushed — is covered by the shell verify suite
(``scripts/fast-sandbox-env/verify/idle-pause.sh``). This module keeps only
the SDK client contract: create with an ``IdlePolicy``, the sandbox
auto-pausing after the idle window, and the SDK's wake retry path —
``Sandbox.connect`` against a paused sandbox retrying until the restore
serves traffic, with no resume API call.

Requires ``IDLE_PAUSE=1 integration-env.sh up`` plus
``OPENSANDBOX_TEST_FSB_TEMPLATE_ID``; ``integration-env.sh idle-e2e`` exports
both. Skipped otherwise and excluded from ``make test``.
"""

import asyncio
import logging
import os
import time
from datetime import timedelta

import pytest
from opensandbox.config import ConnectionConfig
from opensandbox.exceptions import SandboxApiException, SandboxException
from opensandbox.manager import SandboxManager
from opensandbox.models.execd import RunCommandOpts
from opensandbox.models.sandboxes import (
    ActivityProbe,
    IdlePolicy,
    SandboxOrigin,
)
from opensandbox.sandbox import Sandbox

from tests.support.secure_access_assertions import (
    SECURE_ACCESS_HEADER,
    assert_paused_wake_requires_secure_access_async,
    header_value,
)

logger = logging.getLogger(__name__)

FSB_TEMPLATE_ID = os.getenv("OPENSANDBOX_TEST_FSB_TEMPLATE_ID", "")
IDLE_PAUSE_ENABLED = os.getenv("OPENSANDBOX_TEST_IDLE_PAUSE", "") == "1"
FSB_DOMAIN = os.getenv("OPENSANDBOX_TEST_DOMAIN", "127.0.0.1:18080")
FSB_PROTOCOL = os.getenv("OPENSANDBOX_TEST_PROTOCOL", "http")
FSB_API_KEY = os.getenv("OPENSANDBOX_TEST_API_KEY", "fast-sandbox-env")
# The server rejects X < 30, so 30 is the fastest workable value.
IDLE_TIMEOUT = int(os.getenv("OPENSANDBOX_TEST_IDLE_TIMEOUT", "30"))
FSB_SECURE_ACCESS = (
    os.getenv("OPENSANDBOX_TEST_FSB_SECURE_ACCESS", "true").strip().lower()
    in {"1", "true", "yes", "on"}
)

pytestmark = pytest.mark.skipif(
    not FSB_TEMPLATE_ID or not IDLE_PAUSE_ENABLED,
    reason="requires the fsb integration environment with IDLE_PAUSE=1 "
    "(OPENSANDBOX_TEST_FSB_TEMPLATE_ID + OPENSANDBOX_TEST_IDLE_PAUSE)",
)

PAUSE_BUDGET = timedelta(seconds=IDLE_TIMEOUT + 210)
# Same-node restore is fast, but a cross-node restore pulls the full
# checkpoint through DART (minutes for multi-GiB guests).
WAKE_BUDGET = timedelta(seconds=600)


def _connection_config() -> ConnectionConfig:
    return ConnectionConfig(
        domain=FSB_DOMAIN, protocol=FSB_PROTOCOL, api_key=FSB_API_KEY
    )


async def _wait_until(operation, timeout: timedelta, description: str):
    """Poll ``operation`` until it returns truthy (callable, not coroutine)."""
    deadline = time.monotonic() + timeout.total_seconds()
    start = time.monotonic()
    last = None
    while time.monotonic() < deadline:
        result = operation()
        if asyncio.iscoroutine(result):
            result = await result
        last = result
        if result:
            logger.info(
                "[wait] %s: satisfied (%.1fs)",
                description,
                time.monotonic() - start,
            )
            return result
        await asyncio.sleep(2)
    raise AssertionError(
        f"timed out after {timeout} waiting for {description}: {last!r}"
    )


async def _state_is(manager: SandboxManager, sandbox_id: str, state: str) -> bool:
    try:
        info = await manager.get_sandbox_info(sandbox_id)
    except SandboxApiException as exc:
        if exc.status_code == 404:
            return False
        raise
    return info is not None and info.status.state == state


async def _kill_and_wait_gone(
    manager: SandboxManager, sandbox_id: str
) -> None:
    try:
        await manager.kill_sandbox(sandbox_id)
    except Exception as exc:  # noqa: BLE001 - cleanup must never mask failures
        logger.warning("cleanup: kill %s failed: %s", sandbox_id, exc)
    finally:

        async def _gone() -> bool:
            try:
                await manager.get_sandbox_info(sandbox_id)
                return False
            except SandboxApiException as exc:
                return exc.status_code == 404

        await _wait_until(_gone, timedelta(minutes=2), f"sandbox {sandbox_id} deleted")


async def _wake_and_run(
    sandbox_id: str,
    connection_config: ConnectionConfig,
    marker: str,
) -> None:
    """Drive traffic at a paused sandbox until the wake serves it (no resume API call)."""
    deadline = time.monotonic() + WAKE_BUDGET.total_seconds()
    started = time.monotonic()
    last = "no attempt"
    while time.monotonic() < deadline:
        try:
            attached = await Sandbox.connect(
                sandbox_id,
                connection_config=connection_config,
                skip_health_check=True,
            )
            result = await attached.commands.run(f"echo {marker}")
            if result.error is None and marker in result.logs.stdout[0].text:
                logger.info(
                    "wake traffic served after %.1fs",
                    time.monotonic() - started,
                )
                return
            last = f"run error={result.error}"
        except SandboxException as exc:
            last = str(exc)
        await asyncio.sleep(2)
    raise AssertionError(
        f"wake traffic never succeeded within {WAKE_BUDGET}: {last}"
    )


class TestFsbIdlePauseE2E:
    """OSEP-0024 idle-pause/wake SDK contract against the live fsb stack."""

    @pytest.fixture(scope="class")
    def connection_config(self):
        return _connection_config().with_transport_if_missing()

    @pytest.fixture(scope="class")
    async def manager(self, connection_config) -> SandboxManager:
        return await SandboxManager.create(connection_config)

    @pytest.mark.timeout(1800)
    async def test_01_auto_pause_then_wake_on_access(
        self, manager: SandboxManager, connection_config
    ) -> None:
        """An opted-in sandbox (IdlePolicy via the SDK) auto-pauses with zero
        traffic, and the SDK's wake retry path (connect + run, no resume API
        call) serves the next request after the restore."""
        sandbox = await Sandbox.create_from_template(
            FSB_TEMPLATE_ID,
            timeout=timedelta(hours=2),
            connection_config=connection_config,
            idle_policy=IdlePolicy(
                idle_timeout_seconds=IDLE_TIMEOUT, on_idle="pause"
            ),
            metadata={"origin": "fsb-idle-pause-e2e"},
            secure_access=FSB_SECURE_ACCESS,
        )
        logger.info("opted-in sandbox ready: %s", sandbox.id)
        try:
            assert sandbox.origin == SandboxOrigin.TEMPLATE
            ep_before_pause = await sandbox.get_endpoint(44772)
            if FSB_SECURE_ACCESS:
                token = header_value(ep_before_pause.headers, SECURE_ACCESS_HEADER)
                assert token and token.strip()

            result = await sandbox.commands.run("echo pre-idle")
            assert result.error is None

            await _wait_until(
                lambda: _state_is(manager, sandbox.id, "Paused"),
                PAUSE_BUDGET,
                "auto-paused",
            )

            if FSB_SECURE_ACCESS:
                await assert_paused_wake_requires_secure_access_async(
                    ep_before_pause,
                    manager,
                    sandbox.id,
                    protocol=FSB_PROTOCOL,
                )

            await _wake_and_run(sandbox.id, connection_config, "wake-ok")
        finally:
            await _kill_and_wait_gone(manager, sandbox.id)

    @pytest.mark.timeout(1800)
    async def test_02_active_probe_defers_auto_pause_until_workload_reports_idle(
        self, manager: SandboxManager, connection_config
    ) -> None:
        """OSEP-0024 activeProbe: returning ``{"active": true}`` suppresses
        auto-pause past ``idle_timeout_seconds`` with zero client traffic;
        switching to ``{"active": false}`` lets the sweeper auto-pause, and
        wake-on-access preserves the probe hit audit file inside the microVM."""
        probe_port = 18099
        probe_path = "/idle-probe"
        hold_active_seconds = IDLE_TIMEOUT + 25
        sandbox = await Sandbox.create_from_template(
            FSB_TEMPLATE_ID,
            timeout=timedelta(hours=2),
            connection_config=connection_config,
            idle_policy=IdlePolicy(
                idle_timeout_seconds=IDLE_TIMEOUT,
                on_idle="pause",
                active_probe=ActivityProbe(
                    port=probe_port,
                    path=probe_path,
                    timeout_seconds=5,
                ),
            ),
            metadata={"origin": "fsb-idle-active-probe-e2e"},
            secure_access=FSB_SECURE_ACCESS,
        )
        try:
            probe_script = (
                "import json, os, time\n"
                "from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer\n"
                "class ReusableServer(ThreadingHTTPServer):\n"
                "    allow_reuse_address = True\n"
                f"HOLD = {hold_active_seconds}\n"
                "STARTED = time.monotonic()\n"
                "class H(BaseHTTPRequestHandler):\n"
                "    def do_GET(self):\n"
                "        if self.path == '/healthz':\n"
                "            self.send_response(200)\n"
                "            self.send_header('Content-Length', '2')\n"
                "            self.end_headers()\n"
                "            self.wfile.write(b'ok')\n"
                "            return\n"
                "        if self.path != '/idle-probe':\n"
                "            self.send_response(404)\n"
                "            self.end_headers()\n"
                "            return\n"
                "        active = (time.monotonic() - STARTED) < HOLD\n"
                "        skip = self.headers.get('OpenSandbox-Skip-Activity', '')\n"
                "        with open('/tmp/idle-probe-hits.log', 'a', encoding='utf-8') as f:\n"
                "            f.write(f'{active}:{skip}\\n')\n"
                "            f.flush()\n"
                "            os.fsync(f.fileno())\n"
                "        body = json.dumps({'active': active, 'message': 'busy' if active else 'drained'}).encode()\n"
                "        self.send_response(200)\n"
                "        self.send_header('Content-Type', 'application/json')\n"
                "        self.send_header('Content-Length', str(len(body)))\n"
                "        self.end_headers()\n"
                "        self.wfile.write(body)\n"
                "    def log_message(self, *args):\n"
                "        pass\n"
                f"ReusableServer(('0.0.0.0', {probe_port}), H).serve_forever()\n"
            )
            await sandbox.files.write_file("/tmp/idle_probe_srv.py", probe_script)
            bg_res = await sandbox.commands.run(
                "exec python3 /tmp/idle_probe_srv.py",
                opts=RunCommandOpts(background=True),
            )
            assert bg_res.error is None, bg_res.logs
            start_res = await sandbox.commands.run(
                f"for _ in $(seq 1 30); do "
                f"curl -fsS http://127.0.0.1:{probe_port}/healthz >/dev/null 2>&1 && exit 0; "
                f"sleep 0.2; done; exit 1"
            )
            assert start_res.error is None, start_res.logs

            # Zero ingress traffic beyond this point: after IDLE_TIMEOUT + 15s
            # (3 sweeps past the initial idle threshold), active=True must still
            # hold the microVM in Running via control-plane inspection only.
            await asyncio.sleep(IDLE_TIMEOUT + 15)
            info_while_busy = await manager.get_sandbox_info(sandbox.id)
            assert info_while_busy.status.state == "Running", (
                f"activeProbe=true failed to suppress auto-pause: state={info_while_busy.status.state}"
            )

            # Once HOLD elapses, the guest probe reports active=false and the sweeper pauses it.
            await _wait_until(
                lambda: _state_is(manager, sandbox.id, "Paused"),
                PAUSE_BUDGET,
                "auto-paused after activeProbe flipped to false",
            )

            await _wake_and_run(
                sandbox.id, connection_config, "active-probe-wake-ok"
            )
            reattached = await Sandbox.connect(
                sandbox.id, connection_config=connection_config
            )
            # components/ingress strips OpenSandbox-Skip-Activity before forwarding
            # upstream (activity_skip_test.go), so genuine sweeper probes record
            # an empty header value ("True:\n" while busy, "False:\n" when drained).
            hits_log = await reattached.files.read_file("/tmp/idle-probe-hits.log")
            assert "True:\n" in hits_log, (
                f"Expected sweeper activeProbe busy hit with stripped sentinel, got {hits_log!r}"
            )
            assert "False:\n" in hits_log, (
                f"Expected sweeper activeProbe idle hit with stripped sentinel before pause, got {hits_log!r}"
            )
        finally:
            await _kill_and_wait_gone(manager, sandbox.id)

    @pytest.mark.timeout(1800)
    async def test_03_wake_only_idle_policy_never_auto_pauses_but_wakes_on_access(
        self, manager: SandboxManager, connection_config
    ) -> None:
        """OSEP-0024 wake-only policy (omitting ``idle_timeout_seconds``): the
        sandbox is never auto-paused when idle, yet wakes automatically on
        ingress access after an explicit manual ``pause()``."""
        sandbox = await Sandbox.create_from_template(
            FSB_TEMPLATE_ID,
            timeout=timedelta(hours=2),
            connection_config=connection_config,
            idle_policy=IdlePolicy(wake_on_access=True),
            metadata={"origin": "fsb-wake-only-e2e"},
            secure_access=FSB_SECURE_ACCESS,
        )
        try:
            res = await sandbox.commands.run("echo wake-only-init")
            assert res.error is None

            # Remain completely idle past IDLE_TIMEOUT + 15s: wake-only must stay Running.
            await asyncio.sleep(IDLE_TIMEOUT + 15)
            info_after_idle = await manager.get_sandbox_info(sandbox.id)
            assert info_after_idle.status.state == "Running", (
                f"Wake-only sandbox unexpectedly auto-paused: {info_after_idle.status.state}"
            )

            # Manual pause -> traffic wakes it without calling resume API.
            await sandbox.pause()
            await _wait_until(
                lambda: _state_is(manager, sandbox.id, "Paused"),
                timedelta(minutes=4),
                "manually paused wake-only sandbox",
            )
            await _wake_and_run(
                sandbox.id, connection_config, "wake-only-restored"
            )
        finally:
            await _kill_and_wait_gone(manager, sandbox.id)
