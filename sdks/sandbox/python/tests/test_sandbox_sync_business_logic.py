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
from __future__ import annotations

import json
from datetime import timedelta
from uuid import uuid4

import httpx
import pytest

from opensandbox.config.connection_sync import ConnectionConfigSync
from opensandbox.constants import DEFAULT_EGRESS_PORT, DEFAULT_EXECD_PORT
from opensandbox.exceptions import (
    SandboxReadyTimeoutException,
)
from opensandbox.models.diagnostics import DiagnosticContent
from opensandbox.models.sandboxes import (
    LifecycleHook,
    NetworkPolicy,
    NetworkRule,
    SandboxEndpoint,
    SandboxLifecycle,
    SandboxOrigin,
)
from opensandbox.sync.sandbox import SandboxSync


class _Noop:
    pass


class _SandboxServiceStub:
    def __init__(self) -> None:
        self.endpoint_calls: list[tuple[object, int, bool]] = []

    def get_sandbox_endpoint(self, sandbox_id, port: int, use_server_proxy: bool = False) -> SandboxEndpoint:
        self.endpoint_calls.append((sandbox_id, port, use_server_proxy))
        return SandboxEndpoint(endpoint=f"sync-egress:{port}", headers={"X-Egress": "1"})


class _EgressServiceStub:
    def __init__(self) -> None:
        self.patch_calls: list[list[NetworkRule]] = []

    def get_policy(self) -> NetworkPolicy:
        return NetworkPolicy(
            defaultAction="deny",
            egress=[NetworkRule(action="allow", target="pypi.org")],
        )

    def patch_rules(self, rules: list[NetworkRule]) -> None:
        self.patch_calls.append(rules)


class _DiagnosticsServiceStub:
    def __init__(self) -> None:
        self.calls: list[tuple[str, object, str | None]] = []

    def get_logs(self, sandbox_id: str, scope: str) -> DiagnosticContent:
        self.calls.append(("logs", sandbox_id, scope))
        return DiagnosticContent(
            sandboxId=sandbox_id,
            kind="logs",
            scope=scope or "container",
            delivery="inline",
            contentType="text/plain; charset=utf-8",
            content="log line",
            truncated=False,
        )

    def get_events(self, sandbox_id: str, scope: str) -> DiagnosticContent:
        self.calls.append(("events", sandbox_id, scope))
        return DiagnosticContent(
            sandboxId=sandbox_id,
            kind="events",
            scope=scope or "runtime",
            delivery="inline",
            contentType="text/plain; charset=utf-8",
            content="event line",
            truncated=False,
        )


def test_sync_check_ready_limits_final_sleep_to_remaining_timeout(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    clock = [0.0]
    sleep_calls: list[float] = []

    def _monotonic() -> float:
        return clock[0]

    def _sleep(seconds: float) -> None:
        sleep_calls.append(seconds)
        clock[0] += seconds

    monkeypatch.setattr("opensandbox.sync.sandbox.time.time", _monotonic)
    monkeypatch.setattr("opensandbox.sync.sandbox.time.monotonic", _monotonic)
    monkeypatch.setattr("opensandbox.sync.sandbox.time.sleep", _sleep)
    sbx = SandboxSync(
        sandbox_id=str(uuid4()),
        sandbox_service=_Noop(),
        filesystem_service=_Noop(),
        command_service=_Noop(),
        health_service=_Noop(),
        metrics_service=_Noop(),
        egress_service=_EgressServiceStub(),
        diagnostics_service=_DiagnosticsServiceStub(),
        connection_config=ConnectionConfigSync(),
        custom_health_check=lambda _: False,
    )

    with pytest.raises(SandboxReadyTimeoutException):
        sbx.check_ready(
            timeout=timedelta(milliseconds=10),
            polling_interval=timedelta(milliseconds=200),
        )

    assert sleep_calls == [0.01]


def test_sync_check_ready_succeeds_after_retries(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    clock = [0.0]
    sleep_calls: list[float] = []
    calls = {"n": 0}

    def _monotonic() -> float:
        return clock[0]

    def _sleep(seconds: float) -> None:
        sleep_calls.append(seconds)
        clock[0] += seconds

    def _healthy_after_two_failures(_: SandboxSync) -> bool:
        calls["n"] += 1
        return calls["n"] >= 3

    monkeypatch.setattr("opensandbox.sync.sandbox.time.monotonic", _monotonic)
    monkeypatch.setattr("opensandbox.sync.sandbox.time.sleep", _sleep)
    sbx = SandboxSync(
        sandbox_id=str(uuid4()),
        sandbox_service=_Noop(),
        filesystem_service=_Noop(),
        command_service=_Noop(),
        health_service=_Noop(),
        metrics_service=_Noop(),
        egress_service=_EgressServiceStub(),
        diagnostics_service=_DiagnosticsServiceStub(),
        connection_config=ConnectionConfigSync(),
        custom_health_check=_healthy_after_two_failures,
    )

    sbx.check_ready(timeout=timedelta(seconds=1), polling_interval=timedelta(seconds=0.01))

    assert calls["n"] == 3
    assert sleep_calls == [0.01, 0.01]


def test_sync_check_ready_timeout_message_omits_network_configuration_hints() -> None:
    def _always_false(_: SandboxSync) -> bool:
        return False

    sbx = SandboxSync(
        sandbox_id=str(uuid4()),
        sandbox_service=_Noop(),
        filesystem_service=_Noop(),
        command_service=_Noop(),
        health_service=_Noop(),
        metrics_service=_Noop(),
        egress_service=_EgressServiceStub(),
        diagnostics_service=_DiagnosticsServiceStub(),
        connection_config=ConnectionConfigSync(
            domain="10.0.0.2:8080",
            use_server_proxy=False,
        ),
        custom_health_check=_always_false,
    )

    with pytest.raises(SandboxReadyTimeoutException) as exc_info:
        sbx.check_ready(timeout=timedelta(seconds=0.01), polling_interval=timedelta(seconds=0))

    message = str(exc_info.value)
    assert "ConnectionConfig(domain=10.0.0.2:8080, use_server_proxy=False)" in message
    assert "set connectionconfigsync(use_server_proxy=true)" not in message.lower()
    assert "direct sandbox endpoint access" not in message
    assert "[docker].host_ip" not in message


def test_sync_get_egress_policy_uses_injected_egress_service() -> None:
    sbx = SandboxSync(
        sandbox_id=str(uuid4()),
        sandbox_service=_SandboxServiceStub(),
        filesystem_service=_Noop(),
        command_service=_Noop(),
        health_service=_Noop(),
        metrics_service=_Noop(),
        egress_service=_EgressServiceStub(),
        diagnostics_service=_DiagnosticsServiceStub(),
        connection_config=ConnectionConfigSync(use_server_proxy=True),
    )

    policy = sbx.get_egress_policy()

    assert policy.default_action == "deny"
    assert policy.egress is not None
    assert policy.egress[0].target == "pypi.org"


def test_sync_patch_egress_rules_uses_injected_egress_service() -> None:
    svc = _SandboxServiceStub()
    egress_service = _EgressServiceStub()

    sbx = SandboxSync(
        sandbox_id=str(uuid4()),
        sandbox_service=svc,
        filesystem_service=_Noop(),
        command_service=_Noop(),
        health_service=_Noop(),
        metrics_service=_Noop(),
        egress_service=egress_service,
        diagnostics_service=_DiagnosticsServiceStub(),
        connection_config=ConnectionConfigSync(use_server_proxy=False),
    )
    rules = [NetworkRule(action="allow", target="www.github.com")]

    sbx.patch_egress_rules(rules)

    assert svc.endpoint_calls == []
    assert egress_service.patch_calls == [rules]


def test_sync_get_diagnostics_uses_injected_diagnostics_service() -> None:
    diagnostics_service = _DiagnosticsServiceStub()
    sbx = SandboxSync(
        sandbox_id=str(uuid4()),
        sandbox_service=_SandboxServiceStub(),
        filesystem_service=_Noop(),
        command_service=_Noop(),
        health_service=_Noop(),
        metrics_service=_Noop(),
        egress_service=_EgressServiceStub(),
        diagnostics_service=diagnostics_service,
        connection_config=ConnectionConfigSync(use_server_proxy=True),
    )

    logs = sbx.get_diagnostic_logs(scope="container")
    events = sbx.diagnostics.get_events(sbx.id, scope="runtime")

    assert logs.kind == "logs"
    assert events.kind == "events"
    assert diagnostics_service.calls == [
        ("logs", sbx.id, "container"),
        ("events", sbx.id, "runtime"),
    ]


def test_sync_create_resolves_egress_endpoint_and_builds_service(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    egress_service = _EgressServiceStub()
    factory_calls: list[SandboxEndpoint] = []

    class _CreateResponse:
        id = "sync-created"

    class _SandboxServiceCreateStub:
        def __init__(self) -> None:
            self.endpoint_calls: list[tuple[str, int, bool]] = []

        def create_sandbox(self, *_args, **_kwargs):
            return _CreateResponse()

        def get_sandbox_endpoint(self, sandbox_id, port: int, use_server_proxy: bool = False) -> SandboxEndpoint:
            self.endpoint_calls.append((sandbox_id, port, use_server_proxy))
            return SandboxEndpoint(endpoint=f"sync-egress:{port}", headers={"X-Port": str(port)})

        def kill_sandbox(self, _sandbox_id: str) -> None:
            return None

    class _FactoryStub:
        def __init__(self, connection_config: ConnectionConfigSync) -> None:
            self.connection_config = connection_config

        def create_sandbox_service(self):
            return sandbox_service

        def create_filesystem_service(self, endpoint: SandboxEndpoint):
            return _Noop()

        def create_command_service(self, endpoint: SandboxEndpoint):
            return _Noop()

        def create_health_service(self, endpoint: SandboxEndpoint):
            return _Noop()

        def create_metrics_service(self, endpoint: SandboxEndpoint):
            return _Noop()

        def create_egress_service(self, endpoint: SandboxEndpoint) -> _EgressServiceStub:
            factory_calls.append(endpoint)
            return egress_service

        def create_diagnostics_service(self):
            return _DiagnosticsServiceStub()

        def create_isolated_session_service(self, endpoint):
            return _Noop()

    sandbox_service = _SandboxServiceCreateStub()
    monkeypatch.setattr("opensandbox.sync.sandbox.AdapterFactorySync", _FactoryStub)

    SandboxSync.create(
        "python:3.11",
        connection_config=ConnectionConfigSync(use_server_proxy=False),
        health_check=lambda _sbx: True,
    )

    assert sandbox_service.endpoint_calls == [
        ("sync-created", DEFAULT_EXECD_PORT, False),
        ("sync-created", DEFAULT_EGRESS_PORT, False),
    ]
    assert len(factory_calls) == 1
    assert factory_calls == [
        SandboxEndpoint(
            endpoint=f"sync-egress:{DEFAULT_EGRESS_PORT}",
            headers={"X-Port": str(DEFAULT_EGRESS_PORT)},
        )
    ]


def test_sync_create_passes_new_signature_keywords_even_when_unused(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    class _CreateResponse:
        id = "sync-created"

    class _SandboxServiceCreateStub:
        def create_sandbox(
            self,
            spec,
            entrypoint,
            env,
            metadata,
            timeout,
            resource,
            network_policy,
            extensions,
            volumes,
            platform=None,
            secure_access=False,
            snapshot_id=None,
            credential_proxy=None,
            resource_requests=None,
            lifecycle=None,
        ):
            assert spec is not None
            assert entrypoint is not None
            assert isinstance(env, dict)
            assert isinstance(metadata, dict)
            assert timeout is not None
            assert isinstance(resource, dict)
            assert isinstance(network_policy, NetworkPolicy)
            assert isinstance(extensions, dict)
            assert volumes is None
            assert platform is None
            assert secure_access is False
            assert snapshot_id is None
            assert lifecycle is not None
            assert lifecycle.pre_start is not None
            assert lifecycle.pre_start.command == ["/opt/hooks/restore.sh"]
            return _CreateResponse()

        def get_sandbox_endpoint(self, _sandbox_id, port: int, _use_server_proxy: bool = False):
            return SandboxEndpoint(endpoint=f"sync-egress:{port}")

        def kill_sandbox(self, _sandbox_id: str) -> None:
            return None

    class _FactoryStub:
        def __init__(self, _connection_config: ConnectionConfigSync) -> None:
            pass

        def create_sandbox_service(self):
            return _SandboxServiceCreateStub()

        def create_filesystem_service(self, _endpoint):
            return _Noop()

        def create_command_service(self, _endpoint):
            return _Noop()

        def create_health_service(self, _endpoint):
            return _Noop()

        def create_metrics_service(self, _endpoint):
            return _Noop()

        def create_egress_service(self, _endpoint):
            return _EgressServiceStub()

        def create_diagnostics_service(self):
            return _DiagnosticsServiceStub()

        def create_isolated_session_service(self, endpoint):
            return _Noop()

    monkeypatch.setattr("opensandbox.sync.sandbox.AdapterFactorySync", _FactoryStub)
    SandboxSync.create(
        "python:3.11",
        network_policy=NetworkPolicy(
            defaultAction="deny",
            egress=[NetworkRule(action="allow", target="pypi.org")],
        ),
        lifecycle=SandboxLifecycle(
            preStart=LifecycleHook(command=["/opt/hooks/restore.sh"])
        ),
        skip_health_check=True,
    )


def test_sync_create_preserves_manual_cleanup_timeout(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    class _CreateResponse:
        id = "sync-created"

    class _SandboxServiceCreateStub:
        def __init__(self) -> None:
            self.create_calls: list[tuple[tuple[object, ...], dict[str, object]]] = []

        def create_sandbox(self, *args, **kwargs):
            self.create_calls.append((args, kwargs))
            return _CreateResponse()

        def get_sandbox_endpoint(
            self, _sandbox_id, port: int, _use_server_proxy: bool = False
        ) -> SandboxEndpoint:
            return SandboxEndpoint(endpoint=f"sync-egress:{port}")

        def kill_sandbox(self, _sandbox_id: str) -> None:
            return None

    class _FactoryStub:
        def __init__(self, _connection_config: ConnectionConfigSync) -> None:
            pass

        def create_sandbox_service(self):
            return sandbox_service

        def create_filesystem_service(self, _endpoint: SandboxEndpoint):
            return _Noop()

        def create_command_service(self, _endpoint: SandboxEndpoint):
            return _Noop()

        def create_health_service(self, _endpoint: SandboxEndpoint):
            return _Noop()

        def create_metrics_service(self, _endpoint: SandboxEndpoint):
            return _Noop()

        def create_egress_service(self, _endpoint: SandboxEndpoint):
            return _EgressServiceStub()

        def create_diagnostics_service(self):
            return _DiagnosticsServiceStub()

        def create_isolated_session_service(self, endpoint):
            return _Noop()

    sandbox_service = _SandboxServiceCreateStub()
    monkeypatch.setattr("opensandbox.sync.sandbox.AdapterFactorySync", _FactoryStub)

    sandbox = SandboxSync.create(
        "python:3.11",
        timeout=None,
        skip_health_check=True,
        connection_config=ConnectionConfigSync(),
    )

    assert sandbox.id == "sync-created"
    assert len(sandbox_service.create_calls) == 1
    args, kwargs = sandbox_service.create_calls[0]
    assert args == ()
    assert kwargs["timeout"] is None


def test_sync_create_restore_from_snapshot_passes_snapshot_id(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    class _CreateResponse:
        id = "sync-created"

    class _SandboxServiceCreateStub:
        def create_sandbox(
            self,
            spec,
            entrypoint,
            env,
            metadata,
            timeout,
            resource,
            network_policy,
            extensions,
            volumes,
            platform=None,
            secure_access=False,
            snapshot_id=None,
            credential_proxy=None,
            resource_requests=None,
            lifecycle=None,
        ):
            assert isinstance(env, dict)
            assert isinstance(metadata, dict)
            assert timeout is not None
            assert isinstance(resource, dict)
            assert network_policy is None
            assert isinstance(extensions, dict)
            assert volumes is None
            assert platform is None
            assert secure_access is False
            assert snapshot_id == "snap-123"
            assert spec is None
            assert entrypoint is None
            return _CreateResponse()

        def get_sandbox_endpoint(self, _sandbox_id, port: int, _use_server_proxy: bool = False):
            return SandboxEndpoint(endpoint=f"sync-egress:{port}")

        def kill_sandbox(self, _sandbox_id: str) -> None:
            return None

    class _FactoryStub:
        def __init__(self, _connection_config: ConnectionConfigSync) -> None:
            pass

        def create_sandbox_service(self):
            return _SandboxServiceCreateStub()

        def create_filesystem_service(self, _endpoint):
            return _Noop()

        def create_command_service(self, _endpoint):
            return _Noop()

        def create_health_service(self, _endpoint):
            return _Noop()

        def create_metrics_service(self, _endpoint):
            return _Noop()

        def create_egress_service(self, _endpoint):
            return _EgressServiceStub()

        def create_diagnostics_service(self):
            return _DiagnosticsServiceStub()

        def create_isolated_session_service(self, endpoint):
            return _Noop()

    monkeypatch.setattr("opensandbox.sync.sandbox.AdapterFactorySync", _FactoryStub)
    SandboxSync.create(snapshot_id="snap-123", skip_health_check=True)


def test_sync_create_restore_from_snapshot_preserves_custom_entrypoint(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    class _CreateResponse:
        id = "sync-created"

    class _SandboxServiceCreateStub:
        def create_sandbox(
            self,
            spec,
            entrypoint,
            env,
            metadata,
            timeout,
            resource,
            network_policy,
            extensions,
            volumes,
            platform=None,
            secure_access=False,
            snapshot_id=None,
            credential_proxy=None,
            resource_requests=None,
            lifecycle=None,
        ):
            assert isinstance(env, dict)
            assert isinstance(metadata, dict)
            assert timeout is not None
            assert isinstance(resource, dict)
            assert network_policy is None
            assert isinstance(extensions, dict)
            assert volumes is None
            assert platform is None
            assert secure_access is False
            assert snapshot_id == "snap-123"
            assert spec is None
            assert entrypoint == ["python", "app.py"]
            return _CreateResponse()

        def get_sandbox_endpoint(self, _sandbox_id, port: int, _use_server_proxy: bool = False):
            return SandboxEndpoint(endpoint=f"sync-egress:{port}")

        def kill_sandbox(self, _sandbox_id: str) -> None:
            return None

    class _FactoryStub:
        def __init__(self, _connection_config: ConnectionConfigSync) -> None:
            pass

        def create_sandbox_service(self):
            return _SandboxServiceCreateStub()

        def create_filesystem_service(self, _endpoint):
            return _Noop()

        def create_command_service(self, _endpoint):
            return _Noop()

        def create_health_service(self, _endpoint):
            return _Noop()

        def create_metrics_service(self, _endpoint):
            return _Noop()

        def create_egress_service(self, _endpoint):
            return _EgressServiceStub()

        def create_diagnostics_service(self):
            return _DiagnosticsServiceStub()

        def create_isolated_session_service(self, endpoint):
            return _Noop()

    monkeypatch.setattr("opensandbox.sync.sandbox.AdapterFactorySync", _FactoryStub)
    SandboxSync.create(
        snapshot_id="snap-123",
        entrypoint=["python", "app.py"],
        skip_health_check=True,
    )


def test_sync_create_from_template_passes_only_allowed_fields(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    class _CreateResponse:
        id = "sbx-from-template"

    class _SandboxServiceCreateStub:
        def __init__(self) -> None:
            self.template_calls: list[dict[str, object]] = []
            self.endpoint_ports: list[int] = []

        def create_sandbox_from_template(
            self,
            template_id,
            timeout,
            metadata=None,
            network_policy=None,
            extensions=None,
            idle_policy=None,
            env=None,
            volumes=None,
            secure_access=False,
        ):
            self.template_calls.append(
                {
                    "template_id": template_id,
                    "timeout": timeout,
                    "metadata": metadata,
                    "network_policy": network_policy,
                    "extensions": extensions,
                    "idle_policy": idle_policy,
                    "env": env,
                    "volumes": volumes,
                    "secure_access": secure_access,
                }
            )
            return _CreateResponse()

        def get_sandbox_endpoint(
            self, _sandbox_id, port: int, _use_server_proxy: bool = False
        ):
            self.endpoint_ports.append(port)
            return SandboxEndpoint(endpoint=f"sbx.internal:{port}")

        def kill_sandbox(self, _sandbox_id: str) -> None:
            return None

    class _FactoryStub:
        def __init__(self, _connection_config: ConnectionConfigSync) -> None:
            self.service = _SandboxServiceCreateStub()

        def create_sandbox_service(self):
            return self.service

        def create_filesystem_service(self, _endpoint):
            return _Noop()

        def create_command_service(self, _endpoint):
            return _Noop()

        def create_health_service(self, _endpoint):
            return _Noop()

        def create_metrics_service(self, _endpoint):
            return _Noop()

        def create_egress_service(self, _endpoint):
            return _EgressServiceStub()

        def create_network_policy_service(self, _sandbox_id):
            return _Noop()

        def create_diagnostics_service(self):
            return _DiagnosticsServiceStub()

        def create_isolated_session_service(self, endpoint: SandboxEndpoint):
            return _Noop()

    factory = _FactoryStub(ConnectionConfigSync())
    monkeypatch.setattr("opensandbox.sync.sandbox.AdapterFactorySync", lambda _c: factory)

    sandbox = SandboxSync.create_from_template(
        "tpl_1",
        timeout=timedelta(minutes=5),
        extensions={"debug": "true"},
        skip_health_check=True,
    )

    assert sandbox.id == "sbx-from-template"
    assert sandbox.origin == SandboxOrigin.TEMPLATE
    # Template sandboxes must not resolve the egress sidecar endpoint.
    assert factory.service.endpoint_ports == [DEFAULT_EXECD_PORT]
    assert len(factory.service.template_calls) == 1
    call = factory.service.template_calls[0]
    assert call["template_id"] == "tpl_1"
    assert call["timeout"] == timedelta(minutes=5)
    assert call["metadata"] is None
    assert call["network_policy"] is None
    assert call["extensions"] == {"debug": "true"}
    assert call["volumes"] is None
    assert call["secure_access"] is False


def test_sync_create_from_template_passes_secure_access() -> None:
    payloads: list[dict[str, object]] = []

    def handle(request: httpx.Request) -> httpx.Response:
        if request.method == "POST" and request.url.path == "/v1/sandboxes":
            payloads.append(json.loads(request.content))
            return httpx.Response(
                202,
                json={
                    "id": "sbx-from-template",
                    "status": {"state": "Running"},
                    "createdAt": "2026-01-01T00:00:00Z",
                    "entrypoint": ["sleep", "infinity"],
                },
            )
        if request.method == "GET" and "/endpoints/" in request.url.path:
            return httpx.Response(200, json={"endpoint": "sbx.internal:44772"})
        raise AssertionError(f"Unexpected request: {request.method} {request.url}")

    with httpx.MockTransport(handle) as transport:
        sandbox = SandboxSync.create_from_template(
            "tpl_1",
            timeout=timedelta(minutes=5),
            secure_access=True,
            connection_config=ConnectionConfigSync(
                domain="localhost:8080", transport=transport, disable_metrics=True
            ),
            skip_health_check=True,
        )
        try:
            assert payloads == [
                {
                    "templateId": "tpl_1",
                    "timeout": 300,
                    "secureAccess": True,
                }
            ]
        finally:
            sandbox.close()


@pytest.mark.parametrize("env", [{"APP_MODE": "测试", "EMPTY": ""}, None, {}])
def test_sync_create_from_template_serializes_env(env: dict[str, str] | None) -> None:
    payloads: list[dict[str, object]] = []
    endpoint_paths: list[str] = []

    def handle(request: httpx.Request) -> httpx.Response:
        if request.method == "POST" and request.url.path == "/v1/sandboxes":
            payloads.append(json.loads(request.content))
            return httpx.Response(
                202,
                json={
                    "id": "sbx-from-template",
                    "status": {"state": "Running"},
                    "createdAt": "2026-01-01T00:00:00Z",
                    "entrypoint": ["sleep", "infinity"],
                },
            )
        if request.method == "GET" and "/endpoints/" in request.url.path:
            endpoint_paths.append(request.url.path)
            return httpx.Response(200, json={"endpoint": "sbx.internal:44772"})
        raise AssertionError(f"Unexpected request: {request.method} {request.url}")

    with httpx.MockTransport(handle) as transport:
        sandbox = SandboxSync.create_from_template(
            "tpl_1",
            timeout=timedelta(minutes=5),
            env=env,
            metadata={"team": "platform"},
            extensions={"debug": "true"},
            connection_config=ConnectionConfigSync(
                domain="localhost:8080", transport=transport, disable_metrics=True
            ),
            skip_health_check=True,
        )
        try:
            assert sandbox.id == "sbx-from-template"
            assert sandbox.origin == SandboxOrigin.TEMPLATE
            expected: dict[str, object] = {
                "templateId": "tpl_1",
                "timeout": 300,
                "secureAccess": False,
                "metadata": {"team": "platform"},
                "extensions": {"debug": "true"},
            }
            if env:
                expected["env"] = env
            assert payloads == [expected]
            assert endpoint_paths == [
                f"/v1/sandboxes/sbx-from-template/endpoints/{DEFAULT_EXECD_PORT}"
            ]
        finally:
            sandbox.close()


def test_sync_credential_vault_routes_through_egress_service_for_template_sandbox() -> None:
    """Template-backed sandboxes expose the vault through the lifecycle
    control-plane adapter (OSEP-0022): the same object that serves policy
    serves the server-routed vault."""
    sandbox = _make_sync_template_sandbox()
    assert sandbox.credential_vault is sandbox._egress_service


def test_sync_connect_from_template_skips_egress_sidecar(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    class _SandboxServiceConnectStub:
        def __init__(self) -> None:
            self.endpoint_ports: list[int] = []

        def get_sandbox_endpoint(
            self, _sandbox_id, port: int, _use_server_proxy: bool = False
        ):
            self.endpoint_ports.append(port)
            return SandboxEndpoint(
                endpoint=f"sbx.internal:{port}", origin=SandboxOrigin.TEMPLATE
            )

    class _FactoryStub:
        def __init__(self, _connection_config: ConnectionConfigSync) -> None:
            self.service = _SandboxServiceConnectStub()
            self.network_policy_calls: list[str] = []

        def create_sandbox_service(self):
            return self.service

        def create_filesystem_service(self, _endpoint):
            return _Noop()

        def create_command_service(self, _endpoint):
            return _Noop()

        def create_health_service(self, _endpoint):
            return _Noop()

        def create_metrics_service(self, _endpoint):
            return _Noop()

        def create_egress_service(self, _endpoint):
            raise AssertionError("sidecar egress must not be constructed")

        def create_network_policy_service(self, sandbox_id: str):
            self.network_policy_calls.append(sandbox_id)
            return _Noop()

        def create_diagnostics_service(self):
            return _DiagnosticsServiceStub()

        def create_isolated_session_service(self, endpoint: SandboxEndpoint):
            return _Noop()

    factory = _FactoryStub(ConnectionConfigSync())
    monkeypatch.setattr("opensandbox.sync.sandbox.AdapterFactorySync", lambda _c: factory)

    sandbox = SandboxSync.connect("sbx-1", skip_health_check=True)

    assert sandbox.origin == SandboxOrigin.TEMPLATE
    assert factory.service.endpoint_ports == [DEFAULT_EXECD_PORT]
    assert factory.network_policy_calls == ["sbx-1"]
    # The vault rides the same lifecycle adapter the policy uses (OSEP-0022).
    assert sandbox.credential_vault is sandbox._egress_service


def _make_sync_template_sandbox() -> SandboxSync:

    class _StubService:
        pass

    return SandboxSync(
        sandbox_id="sbx-tpl",
        sandbox_service=_StubService(),
        filesystem_service=_Noop(),
        command_service=_Noop(),
        health_service=_Noop(),
        metrics_service=_Noop(),
        egress_service=_Noop(),
        connection_config=ConnectionConfigSync(),
        origin=SandboxOrigin.TEMPLATE,
    )


def test_sync_control_plane_egress_routing_without_template_origin_on_create_connect_resume(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    from opensandbox.models.sandboxes import EgressRouting

    class _CreateResponse:
        id = "sbx-cp"

    class _SandboxServiceControlPlaneStub:
        def __init__(self) -> None:
            self.endpoint_ports: list[int] = []
            self.resumed_ids: list[str] = []

        def create_sandbox(self, **_kwargs):
            return _CreateResponse()

        def resume_sandbox(self, sandbox_id: str) -> None:
            self.resumed_ids.append(sandbox_id)

        def get_sandbox_endpoint(
            self, _sandbox_id, port: int, _use_server_proxy: bool = False
        ):
            if port == DEFAULT_EGRESS_PORT:
                raise AssertionError("port 18080 must not be requested")
            self.endpoint_ports.append(port)
            return SandboxEndpoint(
                endpoint=f"sbx.internal:{port}",
                origin=None,
                egress_routing=EgressRouting.CONTROL_PLANE,
            )

        def kill_sandbox(self, _sandbox_id: str) -> None:
            return None

    class _FactoryStub:
        def __init__(self, _connection_config: ConnectionConfigSync) -> None:
            self.service = _SandboxServiceControlPlaneStub()
            self.policy_service_ids: list[str] = []

        def create_sandbox_service(self):
            return self.service

        def create_filesystem_service(self, _endpoint):
            return _Noop()

        def create_command_service(self, _endpoint):
            return _Noop()

        def create_health_service(self, _endpoint):
            return _Noop()

        def create_metrics_service(self, _endpoint):
            return _Noop()

        def create_egress_service(self, _endpoint):
            raise AssertionError("sidecar egress must not be constructed")

        def create_network_policy_service(self, sandbox_id: str):
            self.policy_service_ids.append(sandbox_id)
            return _Noop()

        def create_diagnostics_service(self):
            return _DiagnosticsServiceStub()

        def create_isolated_session_service(self, endpoint: SandboxEndpoint):
            return _Noop()

    create_factory = _FactoryStub(ConnectionConfigSync())
    monkeypatch.setattr("opensandbox.sync.sandbox.AdapterFactorySync", lambda _c: create_factory)
    created = SandboxSync.create("python:3.11", skip_health_check=True)
    assert created.origin == SandboxOrigin.UNKNOWN
    assert create_factory.service.endpoint_ports == [DEFAULT_EXECD_PORT]
    assert create_factory.policy_service_ids == ["sbx-cp"]

    connect_factory = _FactoryStub(ConnectionConfigSync())
    monkeypatch.setattr("opensandbox.sync.sandbox.AdapterFactorySync", lambda _c: connect_factory)
    connected = SandboxSync.connect("sbx-cp", skip_health_check=True)
    assert connected.origin == SandboxOrigin.UNKNOWN
    assert connect_factory.service.endpoint_ports == [DEFAULT_EXECD_PORT]
    assert connect_factory.policy_service_ids == ["sbx-cp"]

    resume_factory = _FactoryStub(ConnectionConfigSync())
    monkeypatch.setattr("opensandbox.sync.sandbox.AdapterFactorySync", lambda _c: resume_factory)
    resumed = SandboxSync.resume("sbx-cp", skip_health_check=True)
    assert resumed.origin == SandboxOrigin.UNKNOWN
    assert resume_factory.service.resumed_ids == ["sbx-cp"]
    assert resume_factory.service.endpoint_ports == [DEFAULT_EXECD_PORT]
    assert resume_factory.policy_service_ids == ["sbx-cp"]
