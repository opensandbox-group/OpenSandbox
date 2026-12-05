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

from datetime import timedelta
from uuid import uuid4

import pytest

from opensandbox.config.connection_sync import ConnectionConfigSync
from opensandbox.constants import DEFAULT_EGRESS_PORT, DEFAULT_EXECD_PORT
from opensandbox.exceptions import (
    SandboxInternalException,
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


def test_sync_create_defers_egress_endpoint_until_first_policy_call(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    import threading
    from concurrent.futures import ThreadPoolExecutor

    egress_service = _EgressServiceStub()
    factory_calls: list[SandboxEndpoint] = []
    lock = threading.Lock()
    egress_attempts = 0

    class _CreateResponse:
        id = "sync-created"

    class _SandboxServiceCreateStub:
        def __init__(self) -> None:
            self.endpoint_calls: list[tuple[str, int, bool]] = []

        def create_sandbox(self, *_args, **_kwargs):
            return _CreateResponse()

        def get_sandbox_endpoint(self, sandbox_id, port: int, use_server_proxy: bool = False) -> SandboxEndpoint:
            nonlocal egress_attempts
            with lock:
                self.endpoint_calls.append((sandbox_id, port, use_server_proxy))
                if port == DEFAULT_EGRESS_PORT:
                    egress_attempts += 1
                    if egress_attempts == 1:
                        raise RuntimeError("transient sidecar lookup failure")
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

    sbx = SandboxSync.create(
        "python:3.11",
        connection_config=ConnectionConfigSync(use_server_proxy=False),
        health_check=lambda _sbx: True,
    )

    assert sandbox_service.endpoint_calls == [
        ("sync-created", DEFAULT_EXECD_PORT, False),
    ]
    assert factory_calls == []

    with pytest.raises(SandboxInternalException):
        sbx.get_egress_policy()

    with ThreadPoolExecutor(max_workers=8) as pool:
        results = list(pool.map(lambda _: sbx.get_egress_policy(), range(8)))
    assert len(results) == 8

    assert sandbox_service.endpoint_calls == [
        ("sync-created", DEFAULT_EXECD_PORT, False),
        ("sync-created", DEFAULT_EGRESS_PORT, False),
        ("sync-created", DEFAULT_EGRESS_PORT, False),
    ]
    assert factory_calls == [
        SandboxEndpoint(
            endpoint=f"sync-egress:{DEFAULT_EGRESS_PORT}",
            headers={"X-Port": str(DEFAULT_EGRESS_PORT)},
        )
    ]
    sbx.close()


def test_sync_lazy_egress_vault_and_delete_delegation(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    calls: list[str] = []

    class _VaultSyncStub(_EgressServiceStub):
        def delete_rules(self, targets: list[str]) -> None:
            calls.append(f"delete_rules:{','.join(targets)}")

        def create(self, *, credentials, bindings):
            del credentials, bindings
            calls.append("create")
            return _Noop()

        def get(self):
            calls.append("get")
            return _Noop()

        def patch(self, *, expected_revision=None, credentials=None, bindings=None):
            del expected_revision, credentials, bindings
            calls.append("patch")
            return _Noop()

        def delete(self) -> None:
            calls.append("delete")

        def list_credentials(self):
            calls.append("list_credentials")
            return []

        def get_credential(self, name: str):
            calls.append(f"get_credential:{name}")
            return _Noop()

        def list_bindings(self):
            calls.append("list_bindings")
            return []

        def get_binding(self, name: str):
            calls.append(f"get_binding:{name}")
            return _Noop()

    class _SandboxServiceStub:
        def get_sandbox_endpoint(
            self, _sandbox_id, port: int, _use_server_proxy: bool = False
        ) -> SandboxEndpoint:
            return SandboxEndpoint(endpoint=f"sbx.internal:{port}")

    class _FactoryStub:
        def __init__(self, _connection_config: ConnectionConfigSync) -> None:
            pass

        def create_sandbox_service(self):
            return _SandboxServiceStub()

        def create_filesystem_service(self, _endpoint):
            return _Noop()

        def create_command_service(self, _endpoint):
            return _Noop()

        def create_health_service(self, _endpoint):
            return _Noop()

        def create_metrics_service(self, _endpoint):
            return _Noop()

        def create_egress_service(self, _endpoint):
            return _VaultSyncStub()

        def create_diagnostics_service(self):
            return _DiagnosticsServiceStub()

        def create_isolated_session_service(self, endpoint):
            return _Noop()

    monkeypatch.setattr("opensandbox.sync.sandbox.AdapterFactorySync", _FactoryStub)
    sbx = SandboxSync.connect("sbx-sync-vault", skip_health_check=True)
    sbx.patch_egress_rules([NetworkRule(action="allow", target="pypi.org")])
    sbx.delete_egress_rules(["pypi.org"])
    sbx.credential_vault.create(credentials=[], bindings=[])
    sbx.credential_vault.get()
    sbx.credential_vault.patch(expected_revision=1)
    sbx.credential_vault.list_credentials()
    sbx.credential_vault.get_credential("c1")
    sbx.credential_vault.list_bindings()
    sbx.credential_vault.get_binding("b1")
    sbx.credential_vault.delete()
    assert calls == [
        "delete_rules:pypi.org",
        "create",
        "get",
        "patch",
        "list_credentials",
        "get_credential:c1",
        "list_bindings",
        "get_binding:b1",
        "delete",
    ]
    sbx.close()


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
        ):
            self.template_calls.append(
                {
                    "template_id": template_id,
                    "timeout": timeout,
                    "metadata": metadata,
                    "network_policy": network_policy,
                    "extensions": extensions,
                    "idle_policy": idle_policy,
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
