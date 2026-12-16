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

from datetime import datetime, timezone

from opensandbox_server.api.schema import (
    CreateSandboxRequest,
    CreateSandboxResponse,
    ImageSpec,
    ResourceLimits,
    Sandbox,
    SandboxStatus,
)
from opensandbox_server.services.lifecycle_history import (
    _history_metadata,
    _parse_memory_gi,
    load_sandbox_for_history_delete,
    publish_lifecycle_history_shape,
    resolve_history_backend_type,
    schedule_lifecycle_history_create,
    schedule_lifecycle_history_metadata,
    shape_from_pool_manifest,
    shape_from_template_spec,
)


def test_history_metadata_keeps_label_map() -> None:
    assert _history_metadata({"env": "prod", " app ": "zpert"}) == {"env": "prod", "app": "zpert"}


def test_history_metadata_drops_empty() -> None:
    assert _history_metadata(None) is None
    assert _history_metadata({}) == {}
    assert _history_metadata({" ": "x"}) == {}


def test_bare_memory_quantity_is_bytes() -> None:
    assert _parse_memory_gi("1073741824") == 1
    assert _parse_memory_gi("512Mi") == 0.5


_MIN_RUNTIME = {"type": "kubernetes", "execd_image": "example/execd:latest"}


def test_resolve_history_backend_type_from_create_routing(monkeypatch) -> None:
    from opensandbox_server.config import AppConfig

    monkeypatch.setattr(
        "opensandbox_server.services.lifecycle_history.get_config",
        lambda: AppConfig.model_validate({"runtime": _MIN_RUNTIME}),
    )
    base = CreateSandboxRequest(
        image=ImageSpec(uri="img:1"),
        entrypoint=["sleep"],
        timeout=60,
        resourceLimits=ResourceLimits(root={"cpu": "1", "memory": "512Mi"}),
    )
    assert resolve_history_backend_type(base, "sbx-pod-1") == "kubernetes"
    assert resolve_history_backend_type(
        base.model_copy(update={"template_id": "tpl-a"}),
        "sbx-tpl",
    ) == "fast-sandbox"
    assert resolve_history_backend_type(base, "fsb-xyz") == "fast-sandbox"

    fsb_snap = base.model_copy(update={"snapshot_id": "snap-fsb"})
    fsb_snap._resolved_snapshot_backend = "fsb"
    assert resolve_history_backend_type(fsb_snap, "sbx-snap") == "fast-sandbox"

    k8s_snap = base.model_copy(update={"snapshot_id": "snap-k8s"})
    k8s_snap._resolved_snapshot_backend = "kubernetes"
    assert resolve_history_backend_type(k8s_snap, "sbx-snap") == "kubernetes"

    monkeypatch.setattr(
        "opensandbox_server.services.lifecycle_history.get_config",
        lambda: AppConfig.model_validate(
            {"runtime": {"type": "docker", "execd_image": "example/execd:latest"}}
        ),
    )
    assert resolve_history_backend_type(base, "sbx-docker-1") == "docker"


def test_create_route_skips_diagnostic_context_when_history_enabled(monkeypatch) -> None:
    import asyncio

    from fastapi import BackgroundTasks

    from opensandbox_server.api import lifecycle as lifecycle_api
    from opensandbox_server.config import AppConfig
    from opensandbox_server.services import lifecycle_history as history_module

    recorded: dict = {}

    class _Repo:
        def upsert_created(self, **kwargs: object) -> None:
            recorded.update(kwargs)

    class _StubService:
        async def create_sandbox(self, request: CreateSandboxRequest) -> CreateSandboxResponse:
            return CreateSandboxResponse(
                id="sbx-1",
                status=SandboxStatus(state="Pending"),
                createdAt=datetime(2026, 1, 1, tzinfo=timezone.utc),
                entrypoint=["sleep"],
            )

        def get_sandbox_diagnostic_context(self, sandbox_id: str) -> object:
            raise AssertionError("create route must not call get_sandbox_diagnostic_context")

    monkeypatch.setattr(lifecycle_api, "sandbox_service", _StubService())
    monkeypatch.setattr(
        history_module,
        "get_config",
        lambda: AppConfig.model_validate({"runtime": _MIN_RUNTIME}),
    )
    monkeypatch.setattr(history_module, "lifecycle_history_enabled", lambda: True)
    monkeypatch.setattr(history_module, "get_lifecycle_history_repository", lambda: _Repo())
    monkeypatch.setattr(history_module, "_tenant_context", lambda: ("acme", "ns-acme"))

    req = CreateSandboxRequest(
        image=ImageSpec(uri="img:1"),
        entrypoint=["sleep"],
        timeout=60,
        resourceLimits=ResourceLimits(root={"cpu": "1", "memory": "512Mi"}),
    )
    tasks = BackgroundTasks()
    resp = asyncio.run(lifecycle_api.create_sandbox(req, tasks, x_request_id=None))
    assert resp.id == "sbx-1"
    for task in tasks.tasks:
        task.func(*task.args, **task.kwargs)
    assert recorded["backend_type"] == "kubernetes"


def test_batchsandbox_validate_create_request_returns_pool_manifest_with_single_get() -> None:
    from unittest.mock import MagicMock

    from opensandbox_server.config import AppConfig
    from opensandbox_server.services.k8s.batchsandbox_provider import BatchSandboxProvider

    pool_cr = {
        "metadata": {"name": "pool-a"},
        "spec": {
            "template": {
                "spec": {
                    "containers": [
                        {
                            "name": "sandbox",
                            "image": "python:3.11",
                            "resources": {"limits": {"cpu": "2", "memory": "1Gi"}},
                        }
                    ]
                }
            }
        },
    }
    k8s_client = MagicMock()
    k8s_client.get_custom_object.return_value = pool_cr
    app_config = AppConfig.model_validate({"runtime": _MIN_RUNTIME})
    provider = BatchSandboxProvider(k8s_client, app_config=app_config)

    req = CreateSandboxRequest(
        image=ImageSpec(uri="ignored:1"),
        entrypoint=["sleep"],
        timeout=60,
        extensions={"poolRef": "pool-a"},
    )
    manifest = provider.validate_create_request(req, "ns-acme")
    assert manifest is pool_cr
    pool_gets = [
        call
        for call in k8s_client.get_custom_object.call_args_list
        if call.kwargs.get("plural") == "pools"
    ]
    assert len(pool_gets) == 1


def test_delete_lookup_is_skipped_when_audit_is_disabled(monkeypatch) -> None:
    from opensandbox_server.services import lifecycle_history as audit_module

    monkeypatch.setattr(audit_module, "lifecycle_history_enabled", lambda: False)
    called = False

    def load():
        nonlocal called
        called = True
        raise AssertionError("get_sandbox should not run")

    assert load_sandbox_for_history_delete(load) is None
    assert called is False


def test_delete_lookup_swallows_non_http_errors(monkeypatch) -> None:
    from opensandbox_server.services import lifecycle_history as audit_module

    monkeypatch.setattr(audit_module, "lifecycle_history_enabled", lambda: True)

    def load():
        raise RuntimeError("informer timeout")

    assert load_sandbox_for_history_delete(load) is None


def test_pool_manifest_shape_uses_the_sandbox_container() -> None:
    shape = shape_from_pool_manifest(
        {
            "spec": {
                "template": {
                    "spec": {
                        "containers": [
                            {"name": "execd", "image": "execd:1", "resources": {"limits": {"cpu": "100m"}}},
                            {
                                "name": "sandbox",
                                "image": "python:3.11",
                                "resources": {"limits": {"cpu": "2", "memory": "1Gi"}},
                            },
                        ]
                    }
                }
            }
        }
    )
    assert shape.image_uri == "python:3.11"
    assert shape.resource_limits is not None
    assert shape.resource_limits.root == {"cpu": "2", "memory": "1Gi"}


def test_template_shape_uses_source_image_and_defaults() -> None:
    shape = shape_from_template_spec("ubuntu:22.04", None)
    assert shape.image_uri == "ubuntu:22.04"
    assert shape.resource_limits is not None
    assert shape.resource_limits.root["cpu"] == "1"
    assert shape.resource_limits.root["memory"] == "512Mi"


def test_schedule_create_records_published_shape(monkeypatch) -> None:
    from opensandbox_server.services import lifecycle_history as audit_module

    recorded: dict = {}

    class _Repo:
        def upsert_created(self, **kwargs: object) -> None:
            recorded.update(kwargs)

    class _Tasks:
        def __init__(self) -> None:
            self.calls: list = []

        def add_task(self, func, **kwargs) -> None:  # type: ignore[no-untyped-def]
            self.calls.append((func, kwargs))

    from opensandbox_server.config import AppConfig

    monkeypatch.setattr(
        audit_module,
        "get_config",
        lambda: AppConfig.model_validate({"runtime": _MIN_RUNTIME}),
    )
    monkeypatch.setattr(audit_module, "lifecycle_history_enabled", lambda: True)
    monkeypatch.setattr(audit_module, "get_lifecycle_history_repository", lambda: _Repo())
    monkeypatch.setattr(audit_module, "_tenant_context", lambda: ("acme", "ns-acme"))
    publish_lifecycle_history_shape(
        image_uri="pool.example/sandbox:1",
        resource_limits=ResourceLimits(root={"cpu": "2", "memory": "1073741824"}),
    )
    request = CreateSandboxRequest(
        image=ImageSpec(uri="caller.example/ignored:1"),
        entrypoint=["sleep"],
        timeout=60,
        resourceLimits=ResourceLimits(root={"cpu": "100m", "memory": "128Mi"}),
        extensions={"poolRef": "pool-a"},
    )
    response = CreateSandboxResponse(
        id="sbx-pool",
        status=SandboxStatus(state="Pending"),
        createdAt=datetime(2026, 1, 1, tzinfo=timezone.utc),
        entrypoint=["sleep"],
    )
    tasks = _Tasks()
    schedule_lifecycle_history_create(tasks, request, response)  # type: ignore[arg-type]
    tasks.calls[0][0](**tasks.calls[0][1])
    assert recorded["image_uri"] == "pool.example/sandbox:1"
    assert recorded["cpu_limit"] == "2"
    assert recorded["memory_gi"] == 1
    assert recorded["backend_type"] == "kubernetes"


def test_schedule_metadata_patch_records_current_labels(monkeypatch) -> None:
    from opensandbox_server.services import lifecycle_history as audit_module

    recorded: dict = {}

    class _Repo:
        def update_metadata(self, sandbox_id: str, metadata: dict[str, str]) -> None:
            recorded["sandbox_id"] = sandbox_id
            recorded["metadata"] = metadata

    class _Tasks:
        def __init__(self) -> None:
            self.calls: list = []

        def add_task(self, func, **kwargs) -> None:  # type: ignore[no-untyped-def]
            self.calls.append((func, kwargs))

    monkeypatch.setattr(audit_module, "lifecycle_history_enabled", lambda: True)
    monkeypatch.setattr(audit_module, "get_lifecycle_history_repository", lambda: _Repo())
    sandbox = Sandbox(
        id="sbx-prewarm",
        status=SandboxStatus(state="Running"),
        metadata={
            "app": "ai-agent-service",
            "sandbox.pool": "session",
            "sandbox.agentId": "1216497457188864",
        },
        createdAt=datetime(2026, 1, 1, tzinfo=timezone.utc),
    )
    tasks = _Tasks()
    schedule_lifecycle_history_metadata(tasks, sandbox)  # type: ignore[arg-type]
    assert tasks.calls
    tasks.calls[0][0](**tasks.calls[0][1])
    assert recorded["sandbox_id"] == "sbx-prewarm"
    assert recorded["metadata"]["sandbox.agentId"] == "1216497457188864"
    assert recorded["metadata"]["sandbox.pool"] == "session"
