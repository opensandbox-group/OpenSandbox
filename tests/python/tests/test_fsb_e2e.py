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
"""SDK contract e2e for the fast-sandbox (fsb) integration environment.

The deep stack behavior — the create wire-up, policy enforcement and update
convergence, checkpoint durability and route release, recorded-policy carry
across pause/resume and snapshots, vault transfer, idle-pause/wake, and
artifact-store hygiene — is covered by the shell verify stages driven by
``integration-env.sh`` (inline copies mirrored under
``scripts/fast-sandbox-env/verify/``). This module stays deliberately thin: it exercises only the Python
SDK client contract against the live stack — template CRUD, create with a
network policy, the execd surface (commands/files/metrics), diagnostics, the
egress patch/delete methods, pause/resume state fidelity, snapshot
create/restore, and connect re-attach. A separate TCP port-scope test uses
controlled echo listeners to prove packet enforcement and subject isolation.

Requires the fsb integration stack to be up plus
``OPENSANDBOX_TEST_FSB_TEMPLATE_ID`` (the golden-image template built by
the env script's ``template_up`` stage):

    ./scripts/fast-sandbox-env/integration-env.sh up
    cd tests/python
    OPENSANDBOX_TEST_FSB_TEMPLATE_ID="$(cat "$WORK/template-id")" \
        uv run pytest tests/test_fsb_e2e.py

The whole module is skipped when ``OPENSANDBOX_TEST_FSB_TEMPLATE_ID`` is
unset and is excluded from the default ``make test`` run.
"""

import asyncio
import inspect
import ipaddress
import logging
import os
import shlex
import time
from datetime import timedelta

import httpx
import pytest
from opensandbox.config import ConnectionConfig
from opensandbox.exceptions import SandboxApiException
from opensandbox.manager import SandboxManager
from opensandbox.models.isolated import (
    CreateIsolatedSessionRequest,
    IsolatedWorkspaceSpec,
)
from opensandbox.models.sandboxes import (
    NetworkPolicy,
    NetworkRule,
    SandboxOrigin,
)
from opensandbox.models.templates import (
    CreateTemplateRequest,
    TemplateFilter,
    TemplatePhase,
    TemplateReadiness,
)
from opensandbox.sandbox import Sandbox
from pydantic import ValidationError

from tests.support.execd_stream_assertions import (
    assert_metrics_watch_sse_async,
    assert_pty_session_roundtrip_async,
    endpoint_http_url,
)
from tests.support.secure_access_assertions import (
    SECURE_ACCESS_HEADER,
    assert_secure_access_async,
    assert_static_token_enforced_async,
    header_value,
)

logger = logging.getLogger(__name__)

FSB_TEMPLATE_ID = os.getenv("OPENSANDBOX_TEST_FSB_TEMPLATE_ID", "")
FSB_RUNTIME_INIT_POOL = os.getenv("OPENSANDBOX_TEST_FSB_RUNTIME_INIT_POOL", "")
# Set per run by the env's sdk-e2e (native + overlaybd templates differ).
FSB_TEMPLATE_ORIGIN = os.getenv("OPENSANDBOX_TEST_FSB_TEMPLATE_ORIGIN", "fast-sandbox-env")
# alpine ships busybox wget: a real HTTPS request, so egress probes
# exercise both gates of the fsb dns+nft chain (DNS resolution and
# transport). Override with e.g. curlimages/curl if cert-verified curl
# semantics are needed (note: that image defaults to a non-root user).
FSB_TEMPLATE_IMAGE = os.getenv("OPENSANDBOX_TEST_FSB_TEMPLATE_IMAGE", "alpine:3.19")
FSB_PUBLISH_TARGET = os.getenv(
    "OPENSANDBOX_TEST_FSB_PUBLISH_TARGET", "s3://sandbox-images/publish"
)
FSB_DOMAIN = os.getenv("OPENSANDBOX_TEST_DOMAIN", "127.0.0.1:18080")
FSB_PROTOCOL = os.getenv("OPENSANDBOX_TEST_PROTOCOL", "http")
FSB_API_KEY = os.getenv("OPENSANDBOX_TEST_API_KEY", "fast-sandbox-env")
FSB_EGRESS_TARGET_IP = os.getenv("OPENSANDBOX_TEST_FSB_EGRESS_TARGET_IP", "")
FSB_EGRESS_TARGET_DOMAIN = os.getenv(
    "OPENSANDBOX_TEST_FSB_EGRESS_TARGET_DOMAIN", "echo.test"
)
# Enabled by default: integration-env.sh always deploys gateway mode with shared
# secure_access signing keys and execd signing keys.
FSB_SECURE_ACCESS = (
    os.getenv("OPENSANDBOX_TEST_FSB_SECURE_ACCESS", "true").strip().lower()
    in {"1", "true", "yes", "on"}
)
# Baked into the SDK-built template (test_01b) and verified inside a guest
# created from it: the golden image must export it at runtime.
FSB_TEMPLATE_ENV = {"FSB_E2E_MARKER": "env-baked-ok"}

pytestmark = pytest.mark.skipif(
    not FSB_TEMPLATE_ID,
    reason="OPENSANDBOX_TEST_FSB_TEMPLATE_ID is not set (requires the "
    "scripts/fast-sandbox-env integration environment)",
)

# The first create on a cold pool pulls the golden image through DART;
# the shell verify grants it a 600s ping budget.
COLD_READY_TIMEOUT = timedelta(minutes=15)
WARM_READY_TIMEOUT = timedelta(minutes=5)


def _connection_config() -> ConnectionConfig:
    return ConnectionConfig(
        domain=FSB_DOMAIN,
        protocol=FSB_PROTOCOL,
        api_key=FSB_API_KEY,
        request_timeout=timedelta(seconds=120),
    )


async def _wait_until(operation, timeout: timedelta, description: str):
    """Poll ``operation`` until it returns truthy, mirroring the shell wait_for.

    ``operation`` must be a callable (a bare coroutine cannot be re-awaited
    across poll iterations); it may be sync or return an awaitable.
    """
    if not callable(operation):
        raise TypeError(
            "_wait_until expects a callable (e.g. a lambda), not a coroutine "
            "object - a coroutine cannot be re-awaited across iterations"
        )
    deadline = time.monotonic() + timeout.total_seconds()
    start = time.monotonic()
    polls = 0
    last = None
    logger.info("[wait] %s (budget %s)", description, timeout)
    while time.monotonic() < deadline:
        polls += 1
        result = operation()
        if inspect.isawaitable(result):
            result = await result
        last = result
        if result:
            logger.info(
                "[wait] %s: satisfied (polls=%d, %.1fs)",
                description,
                polls,
                time.monotonic() - start,
            )
            return result
        logger.debug("[wait] %s: not satisfied yet (polls=%d)", description, polls)
        await asyncio.sleep(2)
    raise AssertionError(
        f"timed out after {timeout} waiting for {description}: {last!r}"
    )


async def _get_sandbox_info(manager: SandboxManager, sandbox_id: str):
    """get_sandbox_info tolerating a transient 404.

    Right after a fsb create returns, the Sandbox CR may not have propagated
    through the server's informer yet; the GET then 404s even though the
    sandbox exists and serves traffic.
    """
    try:
        return await manager.get_sandbox_info(sandbox_id)
    except SandboxApiException as exc:
        if exc.status_code == 404:
            return None
        raise


async def _state_is(manager: SandboxManager, sandbox_id: str, state: str) -> bool:
    info = await _get_sandbox_info(manager, sandbox_id)
    return info is not None and info.status.state == state


async def _http_reachable_on(sandbox: Sandbox, target: str) -> bool:
    """HTTP-level probe: a real HTTPS GET from inside the guest must succeed."""
    result = await sandbox.commands.run(
        f"curl -fsS -m 8 -o /dev/null https://{target}"
    )
    return result.error is None


async def _http_blocked_on(sandbox: Sandbox, target: str) -> bool:
    result = await sandbox.commands.run(
        f"curl -fsS -m 8 -o /dev/null https://{target}"
    )
    return result.error is not None


async def _get_snapshot(manager: SandboxManager, snapshot_id: str):
    """get_snapshot tolerating a transient 404 (same informer lag as above)."""
    try:
        return await manager.get_snapshot(snapshot_id)
    except SandboxApiException as exc:
        if exc.status_code == 404:
            return None
        raise


async def _kill_and_wait_gone(manager: SandboxManager, sandbox_id: str) -> None:
    try:
        await manager.kill_sandbox(sandbox_id)
    except Exception as exc:  # noqa: BLE001 - cleanup must never mask test failures
        logger.warning("verify cleanup: kill %s failed: %s", sandbox_id, exc)
    finally:

        async def _gone() -> bool:
            try:
                await manager.get_sandbox_info(sandbox_id)
                return False
            except SandboxApiException as exc:
                return exc.status_code == 404

        await _wait_until(_gone, timedelta(minutes=2), f"sandbox {sandbox_id} deleted")


class TestFsbE2E:
    """SDK client contract against the live fsb stack (kept deliberately
    thin — the deep stack behavior is the shell verify suites' job)."""

    @pytest.fixture(scope="class")
    async def connection_config(self):
        # Shared by the manager and every classmethod entry point
        # (create/resume), so all calls hit the integration-env server
        # instead of the SDK default localhost:8080.
        config = _connection_config().with_transport_if_missing()
        yield config
        await config.close_transport_if_owned()

    @pytest.fixture(scope="class")
    async def manager(self, connection_config) -> SandboxManager:
        async with await SandboxManager.create(connection_config) as mgr:
            yield mgr

    @pytest.mark.timeout(600)
    async def test_01_template_catalog_visible(self, manager: SandboxManager) -> None:
        info = await manager.get_template(FSB_TEMPLATE_ID)
        assert info.status.phase == TemplatePhase.SUCCEEDED
        assert info.status.manifest_ref, "template manifestRef is empty"
        assert info.metadata.get("origin") == FSB_TEMPLATE_ORIGIN

        paged = await manager.list_templates(
            TemplateFilter(metadata={"origin": FSB_TEMPLATE_ORIGIN})
        )
        assert FSB_TEMPLATE_ID in [t.template_id for t in paged.template_infos]

    @pytest.mark.timeout(1800)
    async def test_01b_template_crud(
        self, manager: SandboxManager, connection_config
    ) -> None:
        """Full template lifecycle via the SDK: async build -> Succeeded ->
        listed under its metadata filter -> a guest created from it sees the
        baked env -> deleted (404)."""
        created = await manager.create_template(
            CreateTemplateRequest(
                image=FSB_TEMPLATE_IMAGE,
                publish=FSB_PUBLISH_TARGET,
                format="native",
                resource_limits={"cpu": "1", "memory": "512Mi", "disk": "2Gi"},
                env=FSB_TEMPLATE_ENV,
                readiness=TemplateReadiness(warmup_seconds=15),
                metadata={"origin": "fast-sandbox-env-sdk"},
            )
        )
        try:
            assert created.status.phase == TemplatePhase.PENDING

            async def _terminal() -> bool:
                info = await manager.get_template(created.template_id)
                return info.status.phase in {TemplatePhase.SUCCEEDED, TemplatePhase.FAILED}

            await _wait_until(_terminal, timedelta(minutes=10), "build terminal")

            info = await manager.get_template(created.template_id)
            assert info.status.phase == TemplatePhase.SUCCEEDED, (
                f"template build failed: {info.status.message}"
            )
            assert info.status.manifest_ref, "template manifestRef is empty"
            assert info.image == FSB_TEMPLATE_IMAGE
            assert info.env == FSB_TEMPLATE_ENV, (
                f"template env not persisted: {info.env}"
            )

            paged = await manager.list_templates(
                TemplateFilter(metadata={"origin": "fast-sandbox-env-sdk"})
            )
            assert created.template_id in [t.template_id for t in paged.template_infos]

            # Runtime env verification: a sandbox created from this template
            # must see the baked env in the guest process environment.
            sandbox = await Sandbox.create_from_template(
                created.template_id,
                timeout=timedelta(hours=1),
                secure_access=FSB_SECURE_ACCESS,
                ready_timeout=COLD_READY_TIMEOUT,
                connection_config=connection_config,
            )
            try:
                result = await sandbox.commands.run("echo $FSB_E2E_MARKER")
                assert result.error is None
                marker = result.logs.stdout[0].text.strip()
                assert marker == FSB_TEMPLATE_ENV["FSB_E2E_MARKER"], (
                    f"template env not visible in the guest: "
                    f"expected {FSB_TEMPLATE_ENV['FSB_E2E_MARKER']!r}, got {marker!r}"
                )
            finally:
                await _kill_and_wait_gone(manager, sandbox.id)
        finally:
            await manager.delete_template(created.template_id)

        async def _gone() -> bool:
            try:
                await manager.get_template(created.template_id)
                return False
            except SandboxApiException as exc:
                return exc.status_code == 404

        assert await _gone()

    @pytest.mark.skipif(
        not FSB_RUNTIME_INIT_POOL,
        reason="OPENSANDBOX_TEST_FSB_RUNTIME_INIT_POOL is not set (requires a runtime-init-capable pool)",
    )
    @pytest.mark.timeout(1800)
    async def test_01c_template_runtime_env_keeps_prewarmed_entrypoint(
        self, manager: SandboxManager, connection_config
    ) -> None:
        state_dir = "/tmp/fsb-e2e-entrypoint"
        entrypoint = (
            f"set -eu; mkdir -p {state_dir}; "
            f"printf 'started\\n' >> {state_dir}/starts; "
            "read -r pid rest < /proc/self/stat; "
            f"printf '%s\\n' \"$pid\" > {state_dir}/pid; "
            f"cut -d ' ' -f 22 /proc/$pid/stat > {state_dir}/starttime; "
            "exec sleep 86400"
        )
        created = await manager.create_template(
            CreateTemplateRequest(
                image=FSB_TEMPLATE_IMAGE,
                publish=FSB_PUBLISH_TARGET,
                format="native",
                resourceLimits={"cpu": "1", "memory": "512Mi", "disk": "2Gi"},
                entrypoint=["/bin/sh", "-c", entrypoint],
                env=FSB_TEMPLATE_ENV,
                readiness=TemplateReadiness(warmupSeconds=15),
                metadata={"origin": "fast-sandbox-env-sdk-runtime-init"},
            )
        )
        try:
            async def _terminal() -> bool:
                info = await manager.get_template(created.template_id)
                return info.status.phase in {TemplatePhase.SUCCEEDED, TemplatePhase.FAILED}

            await _wait_until(_terminal, timedelta(minutes=10), "runtime-init template build terminal")
            info = await manager.get_template(created.template_id)
            assert info.status.phase == TemplatePhase.SUCCEEDED, (
                f"template build failed: {info.status.message}"
            )

            runtime_env = {
                "FSB_E2E_MARKER": "env-runtime-ok",
                "FSB_E2E_RUNTIME_ONLY": 'runtime "$value" 中文',
            }
            # Without the opt-in extension, passing per-create env must fail fast (400).
            with pytest.raises(SandboxApiException) as rejected:
                await Sandbox.create_from_template(
                    created.template_id,
                    timeout=timedelta(hours=1),
                    secure_access=FSB_SECURE_ACCESS,
                    ready_timeout=COLD_READY_TIMEOUT,
                    env=runtime_env,
                    extensions={"poolRef": FSB_RUNTIME_INIT_POOL},
                    connection_config=connection_config,
                )
            assert rejected.value.status_code == 400
            assert "bootstrap.execd.runtime-init" in str(rejected.value)

            # Without the opt-in extension and without env, legacy template create
            # still works and exposes only the baked template env.
            legacy_sandbox = await Sandbox.create_from_template(
                created.template_id,
                timeout=timedelta(hours=1),
                secure_access=FSB_SECURE_ACCESS,
                ready_timeout=COLD_READY_TIMEOUT,
                extensions={"poolRef": FSB_RUNTIME_INIT_POOL},
                connection_config=connection_config,
            )
            try:
                assert legacy_sandbox.origin == SandboxOrigin.TEMPLATE
                legacy_result = await legacy_sandbox.commands.run(
                    "printf '%s\\n' \"$FSB_E2E_MARKER\" \"$FSB_E2E_RUNTIME_ONLY\""
                )
                assert legacy_result.error is None, legacy_result.error
                assert "".join(item.text for item in legacy_result.logs.stdout).splitlines() == [
                    FSB_TEMPLATE_ENV["FSB_E2E_MARKER"],
                    "",
                ]
            finally:
                try:
                    await _kill_and_wait_gone(manager, legacy_sandbox.id)
                finally:
                    await legacy_sandbox.close()

            sandbox_ids: set[str] = set()
            for env in (None, {}, runtime_env):
                sandbox = await Sandbox.create_from_template(
                    created.template_id,
                    timeout=timedelta(hours=1),
                    secure_access=FSB_SECURE_ACCESS,
                    ready_timeout=COLD_READY_TIMEOUT,
                    env=env,
                    extensions={
                        "poolRef": FSB_RUNTIME_INIT_POOL,
                        "bootstrap.execd.runtime-init": "enable",
                    },
                    connection_config=connection_config,
                )
                try:
                    assert sandbox.id not in sandbox_ids
                    sandbox_ids.add(sandbox.id)
                    assert sandbox.origin == SandboxOrigin.TEMPLATE
                    expected_env = env or FSB_TEMPLATE_ENV
                    pid = int((await sandbox.files.read_file(f"{state_dir}/pid")).strip())
                    starttime = (await sandbox.files.read_file(f"{state_dir}/starttime")).strip()
                    for _ in range(2):
                        result = await sandbox.commands.run(
                            "printf '%s\\n' \"$OPENSANDBOX_ID\" \"$FSB_E2E_MARKER\" \"$FSB_E2E_RUNTIME_ONLY\""
                        )
                        assert result.error is None, result.error
                        assert "".join(item.text for item in result.logs.stdout).splitlines() == [
                            sandbox.id,
                            expected_env["FSB_E2E_MARKER"],
                            expected_env.get("FSB_E2E_RUNTIME_ONLY", ""),
                        ]

                        # The startup log is captured in the golden image; a restart must append a second line.
                        assert (await sandbox.files.read_file(f"{state_dir}/starts")).splitlines() == ["started"]
                        result = await sandbox.commands.run(
                            f"set -eu; kill -0 {pid}; "
                            f"test \"$(cut -d ' ' -f 22 /proc/{pid}/stat)\" = {shlex.quote(starttime)}; "
                            f"tr '\\000' '\\n' < /proc/{pid}/environ | grep '^FSB_E2E_MARKER='"
                        )
                        assert result.error is None, "prewarmed entrypoint exited or restarted"
                        assert "".join(item.text for item in result.logs.stdout).strip() == (
                            f"FSB_E2E_MARKER={FSB_TEMPLATE_ENV['FSB_E2E_MARKER']}"
                        )
                finally:
                    try:
                        await _kill_and_wait_gone(manager, sandbox.id)
                    finally:
                        await sandbox.close()
        finally:
            await manager.delete_template(created.template_id)

    @pytest.mark.timeout(1200)
    async def test_02_sandbox_surface_and_egress_methods(
        self, manager: SandboxManager, connection_config
    ) -> None:
        """SDK create-with-policy, the execd surface, diagnostics, and the
        patch/delete egress methods converging with real traffic. The
        enforcement wire-up itself (networkPolicy -> binding -> nft) is the
        shell verify's job — one reachable probe per method is enough here."""
        sandbox = await Sandbox.create_from_template(
            FSB_TEMPLATE_ID,
            timeout=timedelta(hours=1),
            secure_access=FSB_SECURE_ACCESS,
            ready_timeout=COLD_READY_TIMEOUT,
            connection_config=connection_config,
            metadata={"origin": "fast-sandbox-env-verify"},
            network_policy=NetworkPolicy(
                defaultAction="deny",
                egress=[
                    NetworkRule(action="allow", target="example.com"),
                ],
            ),
        )
        logger.info("sandbox ready: id=%s origin=%s", sandbox.id, sandbox.origin)
        try:
            assert sandbox.origin == SandboxOrigin.TEMPLATE

            if FSB_SECURE_ACCESS:
                await assert_secure_access_async(
                    sandbox,
                    protocol=FSB_PROTOCOL,
                    expect_execd_token=False,
                    expected_signed_prefix="f2.",
                )

            # Execd surface: command execution, filesystem round trip, metrics.
            result = await sandbox.commands.run("echo hello-fsb")
            assert result.error is None
            assert "hello-fsb" in result.logs.stdout[0].text
            await sandbox.files.write_file("/tmp/fsb-e2e.txt", "hello-fsb")
            assert await sandbox.files.read_file("/tmp/fsb-e2e.txt") == "hello-fsb"
            metrics = await sandbox.get_metrics()
            assert metrics.cpu_count > 0
            assert metrics.memory_total_in_mib > 0

            # Diagnostics surface: fsb serves context + inline events; the
            # docker-style container logs endpoint is unsupported (501).
            context = await manager.get_diagnostic_context(sandbox.id)
            current = await sandbox.get_diagnostic_context()
            assert context.sandbox_id == current.sandbox_id == sandbox.id
            assert context.backend_type == current.backend_type == "fast-sandbox"
            assert context.state
            for scope in ("runtime", "all"):
                for events in (
                    await manager.get_diagnostic_events(sandbox.id, scope),
                    await sandbox.get_diagnostic_events(scope),
                ):
                    assert events.sandbox_id == sandbox.id
                    assert events.kind == "events"
                    assert events.scope == scope
                    assert events.delivery == "inline"
                    assert isinstance(events.content, str)
            for get_logs in (
                lambda: manager.get_diagnostic_logs(sandbox.id, "container"),
                lambda: sandbox.get_diagnostic_logs("container"),
            ):
                with pytest.raises(SandboxApiException) as error:
                    await get_logs()
                assert error.value.status_code == 501

            # Egress methods converge with real traffic: PATCH adds an allow
            # rule (pypi.org starts serving), DELETE removes the create-carried
            # one (example.com stops serving).
            await sandbox.patch_egress_rules(
                [NetworkRule(action="allow", target="pypi.org")]
            )
            await _wait_until(
                lambda: _http_reachable_on(sandbox, "pypi.org"),
                timedelta(minutes=2),
                "PATCH enforced: pypi.org reachable",
            )
            await sandbox.delete_egress_rules(["example.com"])
            await _wait_until(
                lambda: _http_blocked_on(sandbox, "example.com"),
                timedelta(minutes=2),
                "DELETE enforced: example.com blocked",
            )
        finally:
            await _kill_and_wait_gone(manager, sandbox.id)

    @pytest.mark.timeout(1200)
    async def test_02b_network_policy_port_scoped_contract(
        self, manager: SandboxManager, connection_config
    ) -> None:
        """TCP scopes round-trip and merge by target and unordered ports."""
        with pytest.raises(ValidationError, match="domain targets"):
            NetworkRule(action="allow", target="echo.test", ports=[443])

        target = "192.0.2.10"
        ip_ports = NetworkRule(action="allow", target=target, ports=[18083, 18082])
        port_only = NetworkRule(action="allow", ports=[8443, 443])
        sandbox = await Sandbox.create_from_template(
            FSB_TEMPLATE_ID,
            timeout=timedelta(hours=1),
            secure_access=FSB_SECURE_ACCESS,
            ready_timeout=COLD_READY_TIMEOUT,
            connection_config=connection_config,
            metadata={"origin": "fsb-port-scope-contract"},
            network_policy=NetworkPolicy(
                defaultAction="deny", egress=[ip_ports, port_only]
            ),
        )
        try:

            async def _expect_rules(expected: list[NetworkRule], stage: str) -> None:
                def _signature(rule: NetworkRule):
                    return (
                        rule.target or "",
                        tuple(sorted(rule.ports or [])),
                        rule.action,
                    )

                async def _matches() -> bool:
                    policy = await sandbox.get_egress_policy()
                    # Compare lists, not sets/dicts: duplicate scopes must fail.
                    return policy.default_action == "deny" and sorted(
                        _signature(rule) for rule in policy.egress or []
                    ) == sorted(_signature(rule) for rule in expected)

                await _wait_until(_matches, timedelta(minutes=2), stage)

            await _expect_rules([ip_ports, port_only], "create preserves TCP ports")

            distinct_scopes = [
                NetworkRule(action="allow", target=target, ports=[443]),
                NetworkRule(action="allow", target=target),
                NetworkRule(action="deny", ports=[25]),
                NetworkRule(action="allow", target="192.0.2.11", ports=[18082]),
            ]
            await sandbox.patch_egress_rules(distinct_scopes)
            await _expect_rules(
                [ip_ports, port_only, *distinct_scopes],
                "PATCH preserves different scopes on the same target",
            )

            ip_ports = NetworkRule(action="deny", target=target, ports=[18082, 18083])
            port_only = NetworkRule(action="deny", ports=[443, 8443])
            await sandbox.patch_egress_rules([ip_ports, port_only])
            await _expect_rules(
                [ip_ports, port_only, *distinct_scopes],
                "PATCH replaces the same unordered port scopes",
            )

            await sandbox.delete_egress_rules([""])
            ip_scopes = [rule for rule in distinct_scopes if rule.target]
            await _expect_rules(
                [ip_ports, *ip_scopes],
                "DELETE empty target removes only port-only scopes",
            )

            await sandbox.delete_egress_rules([target])
            await _expect_rules(
                [rule for rule in ip_scopes if rule.target != target],
                "DELETE IP removes all its scopes and preserves other IPs",
            )
        finally:
            await _kill_and_wait_gone(manager, sandbox.id)

    @pytest.mark.skipif(
        not FSB_EGRESS_TARGET_IP,
        reason="OPENSANDBOX_TEST_FSB_EGRESS_TARGET_IP is not set (requires the "
        "controlled MITM echo fixture; port-scope contract still runs)",
    )
    @pytest.mark.timeout(2700)
    async def test_02c_network_policy_port_scoped_enforcement(
        self, manager: SandboxManager, connection_config
    ) -> None:
        """Fresh TCP flows prove per-subject scopes and L3/L4 deny priority."""
        address = ipaddress.ip_address(FSB_EGRESS_TARGET_IP)
        assert address.version == 4, "the echo fixture must provide an IPv4 address"
        target = str(address)
        domain = FSB_EGRESS_TARGET_DOMAIN
        assert domain, "the echo fixture TLS domain must not be empty"
        main = await Sandbox.create_from_template(
            FSB_TEMPLATE_ID,
            timeout=timedelta(hours=1),
            secure_access=FSB_SECURE_ACCESS,
            ready_timeout=COLD_READY_TIMEOUT,
            connection_config=connection_config,
            metadata={"origin": "fsb-port-scope-main"},
            network_policy=NetworkPolicy(
                defaultAction="deny",
                egress=[NetworkRule(action="allow", target=target, ports=[18082])],
            ),
        )
        control = None
        try:
            # Keep the second create inside try: its failure must clean up main.
            control = await Sandbox.create_from_template(
                FSB_TEMPLATE_ID,
                timeout=timedelta(hours=1),
                secure_access=FSB_SECURE_ACCESS,
                ready_timeout=COLD_READY_TIMEOUT,
                connection_config=connection_config,
                metadata={"origin": "fsb-port-scope-control"},
                network_policy=NetworkPolicy(defaultAction="allow", egress=[]),
            )

            async def _reachable(sandbox: Sandbox, port: int) -> bool:
                # Fresh curl processes avoid established-connection exemptions after policy updates.
                # Local echo fixture responds in <200ms; 2s connect / 3s total bounds denied-drop waits.
                args = [
                    "curl",
                    "-fsS",
                    "--connect-timeout",
                    "2",
                    "-m",
                    "3",
                    "--noproxy",
                    "*",
                    "-o",
                    "/dev/null",
                ]
                if port == 443:
                    args += [
                        "--cacert",
                        "/etc/ssl/certs/ca-certificates.crt",
                        "--resolve",
                        f"{domain}:443:{target}",
                        f"https://{domain}:443/echo",
                    ]
                else:
                    args.append(f"http://{target}:{port}/echo")
                result = await sandbox.commands.run(
                    " ".join(shlex.quote(arg) for arg in args)
                )
                logger.debug("TCP probe %s:%s: %s", sandbox.id, port, result.error)
                return result.error is None

            async def _expect_traffic(
                sandbox: Sandbox, expected: dict[int, bool], stage: str
            ) -> None:
                async def _matches() -> bool:
                    results = await asyncio.gather(
                        *(_reachable(sandbox, port) for port in expected)
                    )
                    return all(
                        got == want
                        for got, want in zip(
                            results, expected.values(), strict=True
                        )
                    )

                await _wait_until(_matches, timedelta(minutes=2), stage)

            all_allowed = {18082: True, 18083: True, 443: True}

            async def _expect_isolated(expected: dict[int, bool], stage: str) -> None:
                await asyncio.gather(
                    _expect_traffic(main, expected, f"{stage}: main"),
                    _expect_traffic(
                        control, all_allowed, f"{stage}: control unchanged"
                    ),
                )

            # A healthy control distinguishes policy drops from fixture failures.
            await _expect_traffic(control, all_allowed, "control fixture baseline")
            await _expect_isolated(
                {18082: True, 18083: False, 443: False}, "create IP+18082 allow"
            )

            await main.patch_egress_rules([NetworkRule(action="allow", ports=[18083])])
            await _expect_isolated(
                {18082: True, 18083: True, 443: False}, "PATCH port-only allow18083"
            )

            await main.patch_egress_rules([NetworkRule(action="deny", target=target)])
            await _expect_isolated(
                {18082: False, 18083: False}, "plain IP deny beats TCP allows"
            )
            await main.delete_egress_rules([target])
            await main.patch_egress_rules(
                [NetworkRule(action="allow", target=target, ports=[18082])]
            )
            await _expect_isolated(
                {18082: True, 18083: True},
                "restore IP+18082 and retain port-only allow",
            )

            tcp_denies = [NetworkRule(action="deny", ports=[18083])]
            await main.patch_egress_rules(
                [NetworkRule(action="deny", target=target, ports=[18082]), *tcp_denies]
            )
            await _expect_isolated(
                {18082: False, 18083: False, 443: False}, "IP+ports and port-only denies"
            )

            # Test CIDR before a plain IP allow can mask a missing scoped rule.
            cidr = f"{target}/32"
            await main.patch_egress_rules(
                [NetworkRule(action="allow", target=cidr, ports=[443])]
            )
            await _expect_isolated(
                {18082: False, 18083: False, 443: True}, "CIDR+443 allows verified TLS"
            )
            tcp_denies.append(NetworkRule(action="deny", ports=[443]))
            await main.patch_egress_rules([tcp_denies[-1]])
            await _expect_isolated(
                {18082: False, 18083: False, 443: False},
                "deny443 uses original MITM port",
            )

            await main.patch_egress_rules([NetworkRule(action="allow", target=target)])
            all_blocked = {18082: False, 18083: False, 443: False}
            await _expect_isolated(all_blocked, "TCP denies still beat plain IP allow")

            tcp_denies.append(NetworkRule(action="deny", ports=[18082]))
            await main.patch_egress_rules(
                [NetworkRule(action="allow", target=target, ports=[18082]), tcp_denies[-1]]
            )
            await _expect_isolated(all_blocked, "port-only denies beat all IP allows")

            await main.pause()
            await _wait_until(
                lambda: _state_is(manager, main.id, "Paused"),
                timedelta(minutes=4),
                "port-scoped sandbox Paused",
            )
            main = await Sandbox.resume(
                main.id,
                connection_config=connection_config,
                resume_timeout=WARM_READY_TIMEOUT,
            )
            policy = await main.get_egress_policy()
            assert policy.default_action == "deny"
            assert sorted(
                (rule.target or "", tuple(sorted(rule.ports or [])), rule.action)
                for rule in policy.egress or []
            ) == sorted(
                (rule.target or "", tuple(sorted(rule.ports or [])), rule.action)
                for rule in [
                    NetworkRule(action="allow", target=target, ports=[18082]),
                    NetworkRule(action="allow", target=cidr, ports=[443]),
                    NetworkRule(action="allow", target=target),
                    *tcp_denies,
                ]
            ), "pause/resume must preserve all TCP scopes and actions"
            await _expect_isolated(all_blocked, "resumed policy still enforced")

            await main.delete_egress_rules([""])
            await _expect_isolated(
                all_allowed, "DELETE port-only denies opens all three ports"
            )
        finally:
            # Even a failed control cleanup must not prevent main cleanup.
            try:
                if control is not None:
                    await _kill_and_wait_gone(manager, control.id)
            finally:
                await _kill_and_wait_gone(manager, main.id)

    @pytest.mark.timeout(1200)
    async def test_03_pause_resume_state_fidelity(
        self, manager: SandboxManager, connection_config
    ) -> None:
        """Pause/resume through the SDK preserves guest state: a regular
        file, a RAM-backed tmpfs file, and continuous uptime survive the
        checkpoint round trip (a reboot would reset uptime to ~0). The
        durability semantics and recorded-policy carry are the shell
        pause/resume verify's job."""
        sandbox = await Sandbox.create_from_template(
            FSB_TEMPLATE_ID,
            timeout=timedelta(hours=1),
            secure_access=FSB_SECURE_ACCESS,
            ready_timeout=COLD_READY_TIMEOUT,
            connection_config=connection_config,
            metadata={"origin": "fast-sandbox-env-pause"},
        )
        try:
            token_before: str | None = None
            if FSB_SECURE_ACCESS:
                ep_before = await sandbox.get_endpoint(44772)
                token_before = header_value(ep_before.headers, SECURE_ACCESS_HEADER)
                assert token_before and token_before.strip()
            await sandbox.files.write_file("/tmp/fsb-state.txt", "pause-state-check")
            await sandbox.commands.run("echo ram-state-check > /dev/shm/fsb-mem.txt")
            uptime_before = float(
                (
                    await sandbox.commands.run("cut -d' ' -f1 /proc/uptime")
                ).logs.stdout[0].text
            )

            await sandbox.pause()
            await _wait_until(
                lambda: _state_is(manager, sandbox.id, "Paused"),
                timedelta(minutes=4),
                "Paused",
            )

            # Resume advances the route generation; Sandbox.resume re-resolves
            # endpoints and reads the sandbox origin from the server header.
            resumed = await Sandbox.resume(
                sandbox.id,
                connection_config=connection_config,
                resume_timeout=WARM_READY_TIMEOUT,
            )
            assert resumed.id == sandbox.id
            assert resumed.origin == SandboxOrigin.TEMPLATE
            assert await resumed.is_healthy()
            if FSB_SECURE_ACCESS:
                resumed_ep = await resumed.get_endpoint(44772)
                assert header_value(resumed_ep.headers, SECURE_ACCESS_HEADER) == token_before
                await assert_static_token_enforced_async(resumed_ep, protocol=FSB_PROTOCOL)

            assert (
                await resumed.files.read_file("/tmp/fsb-state.txt")
                == "pause-state-check"
            )
            assert (
                await resumed.commands.run("cat /dev/shm/fsb-mem.txt")
            ).logs.stdout[0].text.strip() == "ram-state-check"
            uptime_after = float(
                (
                    await resumed.commands.run("cut -d' ' -f1 /proc/uptime")
                ).logs.stdout[0].text
            )
            assert uptime_after >= uptime_before, (
                f"uptime regressed {uptime_before} -> {uptime_after}: "
                "the sandbox rebooted instead of resuming the checkpoint"
            )
        finally:
            await _kill_and_wait_gone(manager, sandbox.id)

    @pytest.mark.timeout(1200)
    async def test_03b_resume_lifetime(
        self, manager: SandboxManager, connection_config
    ) -> None:
        """A short resume lifetime replaces the create deadline and actually expires."""
        sandbox = await Sandbox.create_from_template(
            FSB_TEMPLATE_ID,
            timeout=timedelta(hours=1),
            secure_access=FSB_SECURE_ACCESS,
            ready_timeout=COLD_READY_TIMEOUT,
            connection_config=connection_config,
        )
        try:
            await sandbox.pause()
            await _wait_until(
                lambda: _state_is(manager, sandbox.id, "Paused"),
                timedelta(minutes=4),
                "Paused",
            )
            lifetime = timedelta(seconds=60)
            before = time.time()
            await manager.resume_sandbox(sandbox.id, timeout=lifetime)
            after = time.time()

            async def running_with_new_expiry() -> bool:
                info = await _get_sandbox_info(manager, sandbox.id)
                if not info or info.status.state != "Running" or info.expires_at is None:
                    return False
                # Allow clock skew and informer lag, but exclude the old one-hour deadline.
                start = info.expires_at.timestamp() - lifetime.total_seconds()
                return before - 5 <= start <= after + 5

            await _wait_until(running_with_new_expiry, lifetime, "Running with resume deadline")
            await _wait_until(
                lambda: _state_is(manager, sandbox.id, "Terminated"),
                lifetime + timedelta(minutes=2),
                "Terminated after resume deadline",
            )
            assert time.time() >= before + lifetime.total_seconds() - 5
        finally:
            await _kill_and_wait_gone(manager, sandbox.id)

    @pytest.mark.timeout(1800)
    async def test_04_snapshot_restore_minimal(
        self, manager: SandboxManager, connection_config
    ) -> None:
        """Minimal SDK snapshot round trip: create -> Ready -> restore boots
        the published artifact set (the pre-snapshot file is present in the
        restored guest). The artifact/policy carry detail is the shell
        snapshot verify's job."""
        source = await Sandbox.create_from_template(
            FSB_TEMPLATE_ID,
            timeout=timedelta(hours=1),
            secure_access=FSB_SECURE_ACCESS,
            ready_timeout=COLD_READY_TIMEOUT,
            connection_config=connection_config,
            metadata={"origin": "fast-sandbox-env-snapshot"},
            extensions={"bootstrap.execd.runtime-init": "enable"},
        )
        snapshot_ids: list[str] = []
        try:
            await _wait_until(
                lambda: _state_is(manager, source.id, "Running"),
                timedelta(minutes=5),
                "Running",
            )
            assert await source.is_healthy()
            source_token: str | None = None
            source_execd_token: str | None = None
            if FSB_SECURE_ACCESS:
                source_token, source_execd_token = await assert_secure_access_async(
                    source,
                    protocol=FSB_PROTOCOL,
                    expect_execd_token=True,
                    expected_signed_prefix="f2.",
                )
            result = await source.commands.run("printf '%s\\n' \"$OPENSANDBOX_ID\"")
            assert result.error is None, result.error
            assert "".join(item.text for item in result.logs.stdout).splitlines() == [source.id]

            # State marker written before the snapshot: a restored sandbox
            # boots the artifact set published at dump time, so the file must
            # be present in the restored guest.
            await source.files.write_file(
                "/tmp/fsb-snap-state.txt", "snapshot-state-check"
            )

            snapshot = await manager.create_snapshot(source.id, name="env-verify")
            snapshot_ids.append(snapshot.id)
            assert snapshot.status.state in ("Creating", "Ready")

            if snapshot.status.state != "Ready":
                async def _snapshot_ready(snapshot_id: str) -> bool:
                    info = await _get_snapshot(manager, snapshot_id)
                    return info is not None and info.status.state == "Ready"

                await _wait_until(
                    lambda: _snapshot_ready(snapshot.id),
                    timedelta(minutes=5),
                    f"snapshot {snapshot.id} Ready",
                )

            restore = await Sandbox.create(
                snapshot_id=snapshot.id,
                timeout=timedelta(hours=1),
                secure_access=FSB_SECURE_ACCESS,
                resource={"cpu": "1", "memory": "512Mi", "pids": "128"},
                extensions={"bootstrap.execd.runtime-init": "enable"},
                connection_config=connection_config,
                ready_timeout=timedelta(minutes=10),
            )
            snapshot_ids.append(snapshot.id)
            try:
                assert restore.id != source.id
                assert await restore.is_healthy()
                if FSB_SECURE_ACCESS:
                    restore_token, restore_execd_token = await assert_secure_access_async(
                        restore,
                        protocol=FSB_PROTOCOL,
                        expect_execd_token=True,
                        expected_signed_prefix="f2.",
                    )
                    assert source_token is not None
                    assert restore_token != source_token
                    assert restore_execd_token != source_execd_token
                    await assert_static_token_enforced_async(
                        await restore.get_endpoint(44772),
                        protocol=FSB_PROTOCOL,
                        rejected_token=source_token,
                    )
                result = await restore.commands.run("printf '%s\\n' \"$OPENSANDBOX_ID\"")
                assert result.error is None, result.error
                assert "".join(item.text for item in result.logs.stdout).splitlines() == [restore.id]
                assert (
                    await restore.files.read_file("/tmp/fsb-snap-state.txt")
                    == "snapshot-state-check"
                )
            finally:
                await _kill_and_wait_gone(manager, restore.id)
        finally:
            await _kill_and_wait_gone(manager, source.id)
            for snapshot_id in set(snapshot_ids):
                try:
                    await manager.delete_snapshot(snapshot_id)
                except Exception as exc:  # noqa: BLE001 - best-effort cleanup
                    logger.warning(
                        "verify cleanup: delete snapshot %s failed: %s",
                        snapshot_id,
                        exc,
                    )

    @pytest.mark.timeout(1200)
    async def test_05_connect_reattaches_template_sandbox(
        self, manager: SandboxManager, connection_config
    ) -> None:
        """Sandbox.connect re-attaches to a running template sandbox: the
        server header drives origin auto-detection (control-plane egress),
        and the re-attached instance fully serves execd + reads the
        persisted policy."""
        sandbox = await Sandbox.create_from_template(
            FSB_TEMPLATE_ID,
            timeout=timedelta(hours=1),
            secure_access=FSB_SECURE_ACCESS,
            ready_timeout=COLD_READY_TIMEOUT,
            connection_config=connection_config,
            metadata={"origin": "fast-sandbox-env-connect"},
            network_policy=NetworkPolicy(
                defaultAction="deny",
                egress=[NetworkRule(action="allow", target="example.com")],
            ),
        )
        try:
            attached = await Sandbox.connect(
                sandbox.id, connection_config=connection_config
            )
            assert attached.id == sandbox.id
            assert attached.origin == SandboxOrigin.TEMPLATE
            assert await attached.is_healthy()

            result = await attached.commands.run("echo connect-ok")
            assert result.error is None
            assert "connect-ok" in result.logs.stdout[0].text

            policy = await attached.get_egress_policy()
            assert any(r.target == "example.com" for r in policy.egress or [])
        finally:
            await _kill_and_wait_gone(manager, sandbox.id)

    @pytest.mark.timeout(1200)
    async def test_06_two_hop_pty_websocket_and_metrics_watch_sse(
        self, manager: SandboxManager, connection_config
    ) -> None:
        """Two-hop proxy data plane (ingress-gateway -> fastlet-proxy ->
        Firecracker guest execd): WebSocket PTY upgrade/framing and 1-second
        ``/metrics/watch`` SSE streaming survive end to end without wedging."""
        sandbox = await Sandbox.create_from_template(
            FSB_TEMPLATE_ID,
            timeout=timedelta(hours=1),
            secure_access=FSB_SECURE_ACCESS,
            ready_timeout=COLD_READY_TIMEOUT,
            connection_config=connection_config,
            metadata={"origin": "fast-sandbox-env-streams"},
        )
        try:
            execd_ep = await sandbox.get_endpoint(44772)
            req_headers = execd_ep.build_request_headers(connection_config)

            await assert_pty_session_roundtrip_async(
                execd_ep,
                req_headers,
                marker="fsb-microvm-pty-ok",
                protocol=FSB_PROTOCOL,
                verify_unauthenticated_rejected=FSB_SECURE_ACCESS,
            )

            samples = await assert_metrics_watch_sse_async(
                execd_ep,
                req_headers,
                protocol=FSB_PROTOCOL,
                min_samples=2,
            )
            assert len(samples) >= 2

            # Confirm the guest execd connection remains responsive after closing SSE.
            post_check = await sandbox.commands.run("echo streams-clean-ok")
            assert post_check.error is None
            assert "streams-clean-ok" in post_check.logs.stdout[0].text
        finally:
            await _kill_and_wait_gone(manager, sandbox.id)

    @pytest.mark.timeout(1200)
    async def test_07_guest_kernel_isolated_session_capabilities_and_fail_closed_gate(
        self, manager: SandboxManager, connection_config
    ) -> None:
        """Firecracker guest kernel ``/v1/isolated/*`` compatibility: verify the
        in-guest ``bwrap`` namespace probe & subreaper hardening report, and
        verify either full isolated-session execution (when ``opensandbox-session-gate``
        is staged) or fail-closed ``503`` rejection when the gate helper is absent."""
        sandbox = await Sandbox.create_from_template(
            FSB_TEMPLATE_ID,
            timeout=timedelta(hours=1),
            secure_access=FSB_SECURE_ACCESS,
            ready_timeout=COLD_READY_TIMEOUT,
            connection_config=connection_config,
            metadata={"origin": "fast-sandbox-env-isolated"},
        )
        try:
            execd_ep = await sandbox.get_endpoint(44772)
            req_headers = execd_ep.build_request_headers(connection_config)
            async with httpx.AsyncClient(
                headers=req_headers, timeout=30.0, trust_env=False
            ) as client:
                cap_resp = await client.get(
                    endpoint_http_url(
                        execd_ep,
                        "/v1/isolated/capabilities",
                        protocol=FSB_PROTOCOL,
                    )
                )
                assert cap_resp.status_code == 200, cap_resp.text
                caps = cap_resp.json()
                assert caps.get("isolator") == "bwrap", caps
                assert caps.get("version"), caps
                assert (
                    caps.get("setpriv_available") is True
                    or caps.get("userns_available") is True
                ), f"Guest kernel failed bwrap namespace smoke probe: {caps}"
                hardening = caps.get("hardening") or {}
                assert hardening.get("init_mode") == "subreaper", hardening
                assert hardening.get("signal_shield") is False, hardening

                if caps.get("available") is True:
                    session = await sandbox.isolation.create(
                        CreateIsolatedSessionRequest(
                            workspace=IsolatedWorkspaceSpec(
                                path="/tmp", mode="rw"
                            )
                        )
                    )
                    try:
                        run_res = await session.run("echo fsb-bwrap-guest-ok")
                        assert "fsb-bwrap-guest-ok" in run_res.text
                        await session.files.write_file(
                            "guest-iso.txt", "iso-ok"
                        )
                        assert (
                            await session.files.read_file("guest-iso.txt")
                            == "iso-ok"
                        )
                    finally:
                        await session.delete()
                else:
                    # Without /opt/opensandbox/opensandbox-session-gate staged by
                    # sandboxtemplate-builder, execd must fail closed with 503.
                    create_resp = await client.post(
                        endpoint_http_url(
                            execd_ep,
                            "/v1/isolated/session",
                            protocol=FSB_PROTOCOL,
                        ),
                        json={"workspace": {"path": "/tmp", "mode": "rw"}},
                    )
                    assert create_resp.status_code == 503, create_resp.text
        finally:
            await _kill_and_wait_gone(manager, sandbox.id)
