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

import hmac
import logging
from datetime import datetime, timezone
from unittest.mock import MagicMock

import pytest
from fastapi import FastAPI, Request
from fastapi.testclient import TestClient
from kubernetes.client import ApiException
from pydantic import ValidationError

from opensandbox_server.api.schema import ListSandboxesRequest
from opensandbox_server.config import (
    AppConfig,
    IngressConfig,
    KubernetesRuntimeConfig,
    RuntimeConfig,
    ServerConfig,
    TenantsConfig,
)
from opensandbox_server.middleware.auth import (
    ADMIN_READ_ONLY_ERROR_CODE,
    SANDBOX_API_KEY_HEADER,
    AuthMiddleware,
)
from opensandbox_server.services.constants import SANDBOX_ID_LABEL, SANDBOX_TENANT_LABEL
from opensandbox_server.services.fast_sandbox.service import FastSandboxService
from opensandbox_server.services.k8s.kubernetes_service import KubernetesSandboxService
from opensandbox_server.tenants.context import (
    get_current_tenant,
    is_admin_context,
    set_admin_context,
    set_current_tenant,
)
from opensandbox_server.tenants.models import TenantEntry
from opensandbox_server.tenants.provider import TenantProviderUnavailable


def _multi_tenant_app_config(admin_api_keys: list[str] | None = None) -> AppConfig:
    return AppConfig(
        server=ServerConfig(api_key=None),
        runtime=RuntimeConfig(type="kubernetes", execd_image="opensandbox/execd:latest"),
        kubernetes=KubernetesRuntimeConfig(namespace="default-ns"),
        ingress=IngressConfig(mode="direct"),
        tenants=TenantsConfig(
            provider="file",
            admin_api_keys=admin_api_keys if admin_api_keys is not None else [],
        ),
    )


def _build_multi_tenant_test_app(
    tenant_provider: MagicMock,
    admin_api_keys: list[str] | None = None,
) -> FastAPI:
    app = FastAPI()
    config = _multi_tenant_app_config(admin_api_keys=admin_api_keys)
    app.add_middleware(AuthMiddleware, config=config, tenant_provider=tenant_provider)

    @app.get("/v1/sandboxes")
    def list_sandboxes(request: Request):
        tenant = get_current_tenant()
        return {
            "tenant": tenant.name if tenant else None,
            "is_admin_ctx": is_admin_context(),
            "is_admin_state": getattr(request.state, "is_admin", None),
        }

    @app.head("/v1/sandboxes")
    def head_sandboxes():
        return {}

    @app.options("/v1/sandboxes")
    def options_sandboxes():
        return {"ok": True}

    @app.get("/v1/sandboxes/{sandbox_id}")
    def get_sandbox(sandbox_id: str):
        return {"id": sandbox_id, "is_admin_ctx": is_admin_context()}

    @app.post("/v1/sandboxes")
    def create_sandbox():
        return {"created": True}

    @app.patch("/v1/sandboxes/{sandbox_id}")
    def patch_sandbox(sandbox_id: str):
        return {"patched": sandbox_id}

    @app.delete("/v1/sandboxes/{sandbox_id}")
    def delete_sandbox(sandbox_id: str):
        return {"deleted": sandbox_id}

    @app.post("/v1/sandboxes/{sandbox_id}/pause")
    def pause_sandbox(sandbox_id: str):
        return {"paused": sandbox_id}

    @app.post("/v1/sandboxes/{sandbox_id}/resume")
    def resume_sandbox(sandbox_id: str):
        return {"resumed": sandbox_id}

    @app.post("/v1/sandboxes/{sandbox_id}/renew-expiration")
    def renew_sandbox(sandbox_id: str):
        return {"renewed": sandbox_id}

    @app.get("/health")
    def health():
        return {"ok": True, "is_admin_ctx": is_admin_context()}

    @app.get("/v1/sandboxes/{sandbox_id}/endpoints/{port}")
    def get_endpoint(sandbox_id: str, port: int):
        return {
            "endpoint": f"10.0.0.1:{port}",
            "headers": {"X-EXECD-ACCESS-TOKEN": "secret-token"},
        }

    @app.put("/v1/sandboxes/{sandbox_id}/networkpolicy")
    def replace_network_policy(sandbox_id: str):
        return {"updated": sandbox_id}

    @app.get("/v1/sandboxes/{sandbox_id}/proxy/{port}/{full_path:path}")
    def proxy_get(sandbox_id: str, port: int, full_path: str):
        return {"proxied": True, "sandbox_id": sandbox_id, "port": port, "path": full_path}

    return app


def _make_workload(sandbox_id: str, namespace: str, tenant_name: str | None = None) -> dict:
    labels = {SANDBOX_ID_LABEL: sandbox_id}
    if tenant_name is not None:
        labels[SANDBOX_TENANT_LABEL] = tenant_name
    return {
        "metadata": {
            "name": sandbox_id,
            "namespace": namespace,
            "labels": labels,
            "creationTimestamp": "2026-01-01T00:00:00Z",
        },
        "spec": {},
        "status": {},
    }


def _make_k8s_service(tenant_provider: MagicMock) -> tuple[KubernetesSandboxService, MagicMock]:
    service = KubernetesSandboxService.__new__(KubernetesSandboxService)
    service.namespace = "default-ns"
    service._tenant_provider = tenant_provider
    service._cluster_lookup_forbidden_monotonic = None
    service.k8s_client = MagicMock()

    workload_provider = MagicMock()
    workload_provider.get_status.return_value = {
        "state": "Running",
        "reason": "Ready",
        "message": "ok",
        "last_transition_at": datetime(2026, 1, 1, tzinfo=timezone.utc),
    }
    workload_provider.get_expiration.return_value = datetime(2026, 1, 2, tzinfo=timezone.utc)
    service.workload_provider = workload_provider
    return service, workload_provider


# ---------------------------------------------------------------------------
# Config & Context tests
# ---------------------------------------------------------------------------


def test_tenants_config_admin_api_keys_default_empty():
    cfg = TenantsConfig()
    assert cfg.admin_api_keys == []


def test_tenants_config_admin_api_keys_valid():
    cfg = TenantsConfig(admin_api_keys=["adm-key-1", "adm-key-2"])
    assert cfg.admin_api_keys == ["adm-key-1", "adm-key-2"]
    assert "adm-key-1" not in repr(cfg)
    assert "adm-key-2" not in repr(cfg)


@pytest.mark.parametrize("bad_keys", [[""], ["   "], ["valid-key", "  "]])
def test_tenants_config_admin_api_keys_rejects_blank(bad_keys):
    with pytest.raises(ValidationError) as exc_info:
        TenantsConfig(admin_api_keys=bad_keys)
    assert "admin_api_keys" in str(exc_info.value)
    assert "valid-key" not in str(exc_info.value)


def test_admin_context_default_and_toggle():
    set_admin_context(False)
    assert is_admin_context() is False
    set_admin_context(True)
    assert is_admin_context() is True
    set_admin_context(False)
    assert is_admin_context() is False


# ---------------------------------------------------------------------------
# AuthMiddleware tests
# ---------------------------------------------------------------------------


def test_tenant_key_behavior_unchanged_with_admin_keys_configured():
    tenant_a = TenantEntry(name="team-a", namespace="ns-a", api_keys=("tenant-key-a",))
    provider = MagicMock()
    provider.lookup.side_effect = lambda k: tenant_a if k == "tenant-key-a" else None

    app = _build_multi_tenant_test_app(provider, admin_api_keys=["admin-secret-1"])
    client = TestClient(app)

    headers = {SANDBOX_API_KEY_HEADER: "tenant-key-a"}
    r_get = client.get("/v1/sandboxes", headers=headers)
    assert r_get.status_code == 200
    assert r_get.json() == {
        "tenant": "team-a",
        "is_admin_ctx": False,
        "is_admin_state": False,
    }

    r_post = client.post("/v1/sandboxes", headers=headers)
    assert r_post.status_code == 200
    assert r_post.json() == {"created": True}

    r_proxy = client.get("/v1/sandboxes/sbx-1/proxy/8080/ping", headers=headers)
    assert r_proxy.status_code == 200
    assert r_proxy.json()["proxied"] is True


def test_tenant_key_takes_precedence_over_admin_key():
    """If a key exists in both tenant provider and admin_api_keys, tenant wins (least privilege)."""
    tenant_a = TenantEntry(name="team-a", namespace="ns-a", api_keys=("shared-key",))
    provider = MagicMock()
    provider.lookup.return_value = tenant_a

    app = _build_multi_tenant_test_app(provider, admin_api_keys=["shared-key"])
    client = TestClient(app)

    r = client.get("/v1/sandboxes", headers={SANDBOX_API_KEY_HEADER: "shared-key"})
    assert r.status_code == 200
    assert r.json() == {
        "tenant": "team-a",
        "is_admin_ctx": False,
        "is_admin_state": False,
    }


def test_invalid_key_returns_401_with_or_without_admin_keys():
    provider = MagicMock()
    provider.lookup.return_value = None

    for admin_keys in ([], ["admin-secret-1"]):
        app = _build_multi_tenant_test_app(provider, admin_api_keys=admin_keys)
        client = TestClient(app)
        r = client.get("/v1/sandboxes", headers={SANDBOX_API_KEY_HEADER: "wrong-key"})
        assert r.status_code == 401
        assert r.json()["code"] == "INVALID_API_KEY"


@pytest.mark.parametrize("method", ["GET", "HEAD", "OPTIONS"])
def test_admin_key_allows_read_methods_and_sets_admin_context(method):
    provider = MagicMock()
    provider.lookup.return_value = None

    app = _build_multi_tenant_test_app(provider, admin_api_keys=["admin-secret-1", "admin-secret-2"])
    client = TestClient(app)

    r = client.request(
        method,
        "/v1/sandboxes",
        headers={SANDBOX_API_KEY_HEADER: "admin-secret-2"},
    )
    assert r.status_code == 200
    if method == "GET":
        assert r.json() == {
            "tenant": None,
            "is_admin_ctx": True,
            "is_admin_state": True,
        }


@pytest.mark.parametrize(
    ("method", "path"),
    [
        ("POST", "/v1/sandboxes"),
        ("PATCH", "/v1/sandboxes/sbx-1"),
        ("DELETE", "/v1/sandboxes/sbx-1"),
        ("POST", "/v1/sandboxes/sbx-1/pause"),
        ("POST", "/v1/sandboxes/sbx-1/resume"),
        ("POST", "/v1/sandboxes/sbx-1/renew-expiration"),
        ("PUT", "/v1/sandboxes/sbx-1/networkpolicy"),
    ],
)
def test_admin_key_rejects_write_operations_with_403(method, path):
    provider = MagicMock()
    provider.lookup.return_value = None

    app = _build_multi_tenant_test_app(provider, admin_api_keys=["admin-secret-1"])
    client = TestClient(app)

    r = client.request(method, path, headers={SANDBOX_API_KEY_HEADER: "admin-secret-1"})
    assert r.status_code == 403
    body = r.json()
    assert body["code"] == ADMIN_READ_ONLY_ERROR_CODE
    assert "read-only" in body["message"].lower()


def test_admin_key_rejects_proxy_routes_with_403():
    provider = MagicMock()
    provider.lookup.return_value = None

    app = _build_multi_tenant_test_app(provider, admin_api_keys=["admin-secret-1"])
    client = TestClient(app)

    r = client.get(
        "/v1/sandboxes/sbx-1/proxy/8080/health",
        headers={SANDBOX_API_KEY_HEADER: "admin-secret-1"},
    )
    assert r.status_code == 403
    assert r.json()["code"] == ADMIN_READ_ONLY_ERROR_CODE


def test_admin_key_uses_constant_time_comparison(monkeypatch):
    provider = MagicMock()
    provider.lookup.return_value = None

    calls: list[tuple[str, str]] = []
    real_compare = hmac.compare_digest

    def spy_compare(a: str, b: str) -> bool:
        calls.append((a, b))
        return real_compare(a, b)

    monkeypatch.setattr("opensandbox_server.middleware.auth.hmac.compare_digest", spy_compare)

    app = _build_multi_tenant_test_app(provider, admin_api_keys=["admin-k1", "admin-k2"])
    client = TestClient(app)

    r = client.get("/v1/sandboxes", headers={SANDBOX_API_KEY_HEADER: "admin-k1"})
    assert r.status_code == 200
    # Both configured keys must be checked (no short-circuit leak on position)
    assert len(calls) == 2


def test_admin_key_audit_logs_never_expose_plaintext_key(caplog):
    provider = MagicMock()
    provider.lookup.return_value = None

    secret_key = "super-secret-admin-token-99999"
    app = _build_multi_tenant_test_app(provider, admin_api_keys=[secret_key])
    client = TestClient(app)

    auth_logger = logging.getLogger("opensandbox_server.middleware.auth")
    auth_logger.addHandler(caplog.handler)
    try:
        with caplog.at_level(logging.INFO, logger="opensandbox_server.middleware.auth"):
            r_get = client.get("/v1/sandboxes", headers={SANDBOX_API_KEY_HEADER: secret_key})
            r_post = client.post("/v1/sandboxes", headers={SANDBOX_API_KEY_HEADER: secret_key})
    finally:
        auth_logger.removeHandler(caplog.handler)

    assert r_get.status_code == 200
    assert r_post.status_code == 403

    combined_logs = "\n".join(record.getMessage() for record in caplog.records)
    assert "Admin API key authenticated" in combined_logs
    assert "Admin API key denied on write operation" in combined_logs
    assert "sha256:" in combined_logs
    assert secret_key not in combined_logs


def test_admin_key_fallback_when_tenant_provider_unavailable():
    provider = MagicMock()
    provider.lookup.side_effect = TenantProviderUnavailable("upstream down")

    app = _build_multi_tenant_test_app(provider, admin_api_keys=["admin-secret-1"])
    client = TestClient(app)

    # Admin key still works for reads during provider outage
    r_admin = client.get("/v1/sandboxes", headers={SANDBOX_API_KEY_HEADER: "admin-secret-1"})
    assert r_admin.status_code == 200
    assert r_admin.json()["is_admin_ctx"] is True

    # Admin key is still blocked on writes during provider outage
    r_admin_write = client.post("/v1/sandboxes", headers={SANDBOX_API_KEY_HEADER: "admin-secret-1"})
    assert r_admin_write.status_code == 403
    assert r_admin_write.json()["code"] == ADMIN_READ_ONLY_ERROR_CODE

    # Non-admin key still receives 503
    r_other = client.get("/v1/sandboxes", headers={SANDBOX_API_KEY_HEADER: "unknown-key"})
    assert r_other.status_code == 503
    assert r_other.json()["code"] == "TENANT_PROVIDER_UNAVAILABLE"


# ---------------------------------------------------------------------------
# KubernetesSandboxService cross-tenant read aggregation tests
# ---------------------------------------------------------------------------


def test_k8s_list_sandboxes_admin_aggregates_and_deduplicates_namespaces():
    provider = MagicMock()
    provider.supports_enumeration = True
    provider.list_tenants.return_value = [
        TenantEntry(name="team-a", namespace="ns-a", api_keys=("ka",)),
        TenantEntry(name="team-b", namespace="ns-b", api_keys=("kb",)),
        TenantEntry(name="team-c", namespace="ns-b", api_keys=("kc",)),  # shares ns-b
        TenantEntry(name="team-default", namespace="default-ns", api_keys=("kd",)),
    ]
    service, workload_provider = _make_k8s_service(provider)

    by_ns = {
        "default-ns": [_make_workload("sbx-default", "default-ns")],
        "ns-a": [_make_workload("sbx-a1", "ns-a", "team-a")],
        "ns-b": [
            _make_workload("sbx-b1", "ns-b", "team-b"),
            _make_workload("sbx-c1", "ns-b", "team-c"),
        ],
    }
    queried_namespaces: list[str] = []

    def fake_list_workloads(namespace: str, label_selector: str | None = None):
        queried_namespaces.append(namespace)
        return by_ns.get(namespace, [])

    workload_provider.list_workloads.side_effect = fake_list_workloads

    set_current_tenant(None)
    set_admin_context(True)
    try:
        resp = service.list_sandboxes(ListSandboxesRequest.model_validate({}))
    finally:
        set_admin_context(False)

    assert queried_namespaces == ["default-ns", "ns-a", "ns-b"]
    ids = {item.id for item in resp.items}
    assert ids == {"sbx-default", "sbx-a1", "sbx-b1", "sbx-c1"}


def test_k8s_list_sandboxes_tenant_remains_scoped_to_own_namespace():
    tenant_a = TenantEntry(name="team-a", namespace="ns-a", api_keys=("ka",))
    provider = MagicMock()
    provider.supports_enumeration = True
    provider.list_tenants.return_value = [
        tenant_a,
        TenantEntry(name="team-b", namespace="ns-b", api_keys=("kb",)),
    ]
    service, workload_provider = _make_k8s_service(provider)
    workload_provider.list_workloads.return_value = [
        _make_workload("sbx-a1", "ns-a", "team-a"),
        _make_workload("sbx-other", "ns-a", "team-other"),
    ]

    set_current_tenant(tenant_a)
    set_admin_context(False)
    try:
        resp = service.list_sandboxes(ListSandboxesRequest.model_validate({}))
    finally:
        set_current_tenant(None)

    workload_provider.list_workloads.assert_called_once()
    assert workload_provider.list_workloads.call_args.kwargs["namespace"] == "ns-a"
    assert [item.id for item in resp.items] == ["sbx-a1"]


def test_k8s_list_sandboxes_admin_skips_404_namespace():
    provider = MagicMock()
    provider.supports_enumeration = True
    provider.list_tenants.return_value = [
        TenantEntry(name="team-a", namespace="ns-a", api_keys=("ka",)),
        TenantEntry(name="team-gone", namespace="ns-gone", api_keys=("kg",)),
    ]
    service, workload_provider = _make_k8s_service(provider)

    def fake_list_workloads(namespace: str, label_selector: str | None = None):
        if namespace == "ns-gone":
            raise ApiException(status=404, reason="Not Found")
        if namespace == "ns-a":
            return [_make_workload("sbx-a1", "ns-a", "team-a")]
        return []

    workload_provider.list_workloads.side_effect = fake_list_workloads

    set_current_tenant(None)
    set_admin_context(True)
    try:
        sandboxes = service.list_sandbox_objects()
    finally:
        set_admin_context(False)

    assert [s.id for s in sandboxes] == ["sbx-a1"]


def test_k8s_list_sandboxes_admin_non_enumerable_provider_uses_cluster_wide_then_fallback():
    provider = MagicMock()
    provider.supports_enumeration = False
    provider.list_tenants.return_value = [
        TenantEntry(name="team-a", namespace="ns-a", api_keys=("ka",)),
    ]
    service, workload_provider = _make_k8s_service(provider)
    workload_provider.list_workloads_all_namespaces.return_value = [
        _make_workload("sbx-a1", "ns-a", "team-a"),
        _make_workload("sbx-z1", "ns-z", "team-z"),
    ]

    set_current_tenant(None)
    set_admin_context(True)
    try:
        sandboxes = service.list_sandbox_objects()
    finally:
        set_admin_context(False)

    assert {s.id for s in sandboxes} == {"sbx-a1", "sbx-z1"}

    # When cluster-wide list returns 403, fall back to known namespaces
    workload_provider.list_workloads_all_namespaces.side_effect = ApiException(status=403)
    workload_provider.list_workloads.side_effect = lambda namespace, label_selector=None: (
        [_make_workload("sbx-a1", "ns-a", "team-a")] if namespace == "ns-a" else []
    )

    set_current_tenant(None)
    set_admin_context(True)
    try:
        sandboxes_fallback = service.list_sandbox_objects()
    finally:
        set_admin_context(False)

    assert [s.id for s in sandboxes_fallback] == ["sbx-a1"]


def test_k8s_get_sandbox_admin_finds_sandbox_in_tenant_namespace():
    provider = MagicMock()
    provider.supports_enumeration = True
    provider.list_tenants.return_value = [
        TenantEntry(name="team-a", namespace="ns-a", api_keys=("ka",)),
        TenantEntry(name="team-b", namespace="ns-b", api_keys=("kb",)),
    ]
    service, workload_provider = _make_k8s_service(provider)
    target = _make_workload("sbx-b1", "ns-b", "team-b")

    def fake_get_workload(sandbox_id: str, namespace: str):
        if sandbox_id == "sbx-b1" and namespace == "ns-b":
            return target
        return None

    workload_provider.get_workload.side_effect = fake_get_workload

    set_current_tenant(None)
    set_admin_context(True)
    try:
        sandbox = service.get_sandbox("sbx-b1")
    finally:
        set_admin_context(False)

    assert sandbox.id == "sbx-b1"


def test_k8s_find_pod_for_sandbox_admin_resolves_tenant_namespace():
    provider = MagicMock()
    provider.supports_enumeration = True
    provider.list_tenants.return_value = [
        TenantEntry(name="team-b", namespace="ns-b", api_keys=("kb",)),
    ]
    service, workload_provider = _make_k8s_service(provider)
    target = _make_workload("sbx-b1", "ns-b", "team-b")
    workload_provider.get_workload.side_effect = lambda sandbox_id, namespace: (
        target if sandbox_id == "sbx-b1" and namespace == "ns-b" else None
    )
    mock_pod = MagicMock()
    mock_pod.metadata.name = "pod-b1"
    mock_pod.metadata.namespace = "ns-b"
    mock_k8s_client = MagicMock()
    mock_k8s_client.list_pods.return_value = [mock_pod]
    service.k8s_client = mock_k8s_client

    set_current_tenant(None)
    set_admin_context(True)
    try:
        pod = service._find_pod_for_sandbox("sbx-b1")
    finally:
        set_admin_context(False)

    assert pod is mock_pod
    mock_k8s_client.list_pods.assert_called_once_with(
        namespace="ns-b",
        label_selector=f"{SANDBOX_ID_LABEL}=sbx-b1",
    )


# ---------------------------------------------------------------------------
# FastSandboxService cross-tenant list aggregation test
# ---------------------------------------------------------------------------


def test_fsb_list_sandbox_objects_admin_aggregates_namespaces(monkeypatch):
    service = FastSandboxService.__new__(FastSandboxService)
    service._k8s = MagicMock(namespace="default-ns")
    provider = MagicMock()
    provider.list_tenants.return_value = [
        TenantEntry(name="team-a", namespace="ns-a", api_keys=("ka",)),
        TenantEntry(name="team-b", namespace="ns-b", api_keys=("kb",)),
        TenantEntry(name="team-b2", namespace="ns-b", api_keys=("kb2",)),
    ]
    service._tenant_provider = provider
    service._cr_reader = MagicMock()
    service._cr_reader.list.side_effect = lambda ns, **_: [{"ns": ns}]

    monkeypatch.setattr(
        "opensandbox_server.services.fast_sandbox.service.sandbox_from_cr",
        lambda cr: cr["ns"],
    )

    set_current_tenant(None)
    set_admin_context(True)
    try:
        result = service.list_sandbox_objects()
    finally:
        set_admin_context(False)

    assert result == ["default-ns", "ns-a", "ns-b"]

    # Non-admin tenant remains scoped to its own namespace
    tenant_a = TenantEntry(name="team-a", namespace="ns-a", api_keys=("ka",))
    set_current_tenant(tenant_a)
    set_admin_context(False)
    try:
        tenant_result = service.list_sandbox_objects()
    finally:
        set_current_tenant(None)

    assert tenant_result == ["ns-a"]


@pytest.mark.parametrize(
    "path",
    [
        "/v1/sandboxes/sbx-1/endpoints/44772",
        "/sandboxes/sbx-1/endpoints/44772",
        "/v1/sandboxes/sbx-1/foo/../endpoints/44772",
        "/v1/sandboxes/sbx-1/foo/../proxy/8080/ping",
    ],
)
def test_admin_key_denied_on_endpoint_and_normalized_data_plane_routes(path: str):
    tenant = TenantEntry(name="team-a", namespace="ns-a", api_keys=("sk-tenant-a",))
    provider = MagicMock()
    provider.lookup.side_effect = lambda key: tenant if key == "sk-tenant-a" else None

    app = _build_multi_tenant_test_app(provider, admin_api_keys=["sk-admin-secret"])
    client = TestClient(app)

    resp = client.get(path, headers={SANDBOX_API_KEY_HEADER: "sk-admin-secret"})
    assert resp.status_code == 403
    assert resp.json()["code"] == ADMIN_READ_ONLY_ERROR_CODE
    assert "secret-token" not in resp.text


def test_tenant_key_still_allowed_on_endpoint_route():
    tenant = TenantEntry(name="team-a", namespace="ns-a", api_keys=("sk-tenant-a",))
    provider = MagicMock()
    provider.lookup.side_effect = lambda key: tenant if key == "sk-tenant-a" else None

    app = _build_multi_tenant_test_app(provider, admin_api_keys=["sk-admin-secret"])
    client = TestClient(app)

    resp = client.get(
        "/v1/sandboxes/sbx-1/endpoints/44772",
        headers={SANDBOX_API_KEY_HEADER: "sk-tenant-a"},
    )
    assert resp.status_code == 200
    assert resp.json()["endpoint"] == "10.0.0.1:44772"


def test_exempt_health_resets_admin_context():
    provider = MagicMock()
    provider.lookup.return_value = None
    app = _build_multi_tenant_test_app(provider, admin_api_keys=["sk-admin-secret"])
    client = TestClient(app)

    set_admin_context(True)
    try:
        resp = client.get("/health")
        assert resp.status_code == 200
        assert resp.json()["is_admin_ctx"] is False
    finally:
        set_admin_context(False)


@pytest.mark.asyncio
async def test_websocket_proxy_auth_rejects_admin_key():
    from unittest.mock import AsyncMock

    from opensandbox_server.api.proxy import _authenticate_websocket_tenant

    provider = MagicMock()
    provider.lookup.return_value = None

    websocket = MagicMock()
    websocket.app.state.tenant_provider = provider
    websocket.headers = {SANDBOX_API_KEY_HEADER: "sk-admin-secret"}
    closed: list[tuple[int, str]] = []

    async def fake_close(code: int = 1000, reason: str = "") -> None:
        closed.append((code, reason))

    websocket.accept = AsyncMock()
    websocket.close = fake_close
    websocket.client_state = MagicMock()

    ok = await _authenticate_websocket_tenant(websocket)
    assert ok is False
    assert closed == [(1008, "invalid API key")]


@pytest.mark.parametrize(
    ("raw_path", "expected_kind"),
    [
        ("/v1/sandboxes/sbx-1/endpoints/44772", "endpoint"),
        ("/v1/sandboxes/sbx-1/endpoints/+44772", "endpoint"),
        ("/v1/sandboxes/sbx-1/foo/../endpoints/44772", "endpoint"),
        ("//v1/sandboxes/sbx-1/endpoints/44772", "endpoint"),
        ("/v1/sandboxes/sbx-1/proxy/8080/ping", "proxy"),
        ("/v1/sandboxes/sbx-1/proxy/+8080/health", "proxy"),
        ("/v1/sandboxes/sbx-1/proxy/+8080", "proxy"),
        ("/v1/sandboxes/sbx-1/foo/../proxy/8080/ping", "proxy"),
        ("//v1/sandboxes/sbx-1/proxy/8080", "proxy"),
    ],
)
def test_is_admin_denied_data_plane_path_handles_normalization(
    raw_path: str, expected_kind: str
):
    denied, kind = AuthMiddleware._is_admin_denied_data_plane_path(raw_path)
    assert denied is True
    assert kind == expected_kind


def test_single_tenant_proxy_exemption_keeps_strict_digit_only_port_regex():
    assert AuthMiddleware._is_proxy_path("/v1/sandboxes/sbx-1/proxy/8080/health") is True
    assert AuthMiddleware._is_proxy_path("/v1/sandboxes/sbx-1/proxy/+8080/health") is False
    assert AuthMiddleware._is_proxy_path("/v1/sandboxes/sbx-1/proxy/-1/health") is False


def test_admin_key_denied_on_actual_proxy_router_with_signed_port_spelling(monkeypatch):
    from fastapi import HTTPException

    from opensandbox_server.api import lifecycle, proxy as proxy_api

    tenant = TenantEntry(name="team-a", namespace="ns-a", api_keys=("sk-tenant-a",))
    provider = MagicMock()
    provider.lookup.side_effect = lambda key: tenant if key == "sk-tenant-a" else None

    fake_service = MagicMock()
    fake_service.get_endpoint.side_effect = HTTPException(
        status_code=404,
        detail={"code": "SANDBOX_NOT_FOUND", "message": "not found"},
    )
    monkeypatch.setattr(lifecycle, "sandbox_service", fake_service)

    app = FastAPI()
    config = _multi_tenant_app_config(admin_api_keys=["sk-admin-secret"])
    app.add_middleware(AuthMiddleware, config=config, tenant_provider=provider)
    app.include_router(proxy_api.router, prefix="/v1")
    client = TestClient(app)

    for path in (
        "/v1/sandboxes/sbx-1/proxy/+8080/health",
        "/v1/sandboxes/sbx-1/proxy/+8080",
        "/v1/sandboxes/sbx-1/proxy/-1/health",
    ):
        resp = client.get(path, headers={SANDBOX_API_KEY_HEADER: "sk-admin-secret"})
        assert resp.status_code == 403, f"expected 403 for {path}, got {resp.status_code}"
        assert resp.json()["code"] == ADMIN_READ_ONLY_ERROR_CODE
    fake_service.get_endpoint.assert_not_called()

    # Confirm the actual FastAPI proxy router parses `+8080` as int(8080) for a tenant key.
    tenant_resp = client.get(
        "/v1/sandboxes/sbx-1/proxy/+8080/health",
        headers={SANDBOX_API_KEY_HEADER: "sk-tenant-a"},
    )
    assert tenant_resp.status_code == 404
    fake_service.get_endpoint.assert_called_once()
    assert fake_service.get_endpoint.call_args.args[:2] == ("sbx-1", 8080)


def test_admin_key_comparison_supports_non_ascii_keys_and_headers():
    provider = MagicMock()
    provider.lookup.return_value = None

    app = _build_multi_tenant_test_app(provider, admin_api_keys=["clé", "valid-admin"])
    client = TestClient(app)

    ok_resp = client.get(
        "/v1/sandboxes",
        headers={SANDBOX_API_KEY_HEADER: "valid-admin"},
    )
    assert ok_resp.status_code == 200
    assert ok_resp.json()["is_admin_ctx"] is True

    bad_resp = client.get(
        "/v1/sandboxes",
        headers={SANDBOX_API_KEY_HEADER: "wrong-key"},
    )
    assert bad_resp.status_code == 401
    assert bad_resp.json()["code"] == "INVALID_API_KEY"

    # Direct middleware check covers UTF-8 non-ASCII candidates and inputs without TypeError.
    middleware = AuthMiddleware(
        app,
        config=_multi_tenant_app_config(admin_api_keys=["clé", "valid-admin"]),
        tenant_provider=provider,
    )
    assert middleware._is_admin_api_key("clé") is True
    assert middleware._is_admin_api_key("valid-admin") is True
    assert middleware._is_admin_api_key("autre-clé") is False

    ascii_only_middleware = AuthMiddleware(
        app,
        config=_multi_tenant_app_config(admin_api_keys=["valid-admin"]),
        tenant_provider=provider,
    )
    assert ascii_only_middleware._is_admin_api_key("clé") is False


def test_fsb_list_sandbox_objects_admin_http_provider_uses_cluster_wide_list(monkeypatch):
    service = FastSandboxService.__new__(FastSandboxService)
    service._k8s = MagicMock(namespace="default-ns")
    provider = MagicMock()
    provider.supports_enumeration = False
    provider.list_tenants.return_value = []  # empty cache right after server restart
    service._tenant_provider = provider
    service._cr_reader = MagicMock()
    service._cr_reader.list_all_namespaces.return_value = [
        {"ns": "default-ns", "id": "fsb-1"},
        {"ns": "ns-unseen-tenant", "id": "fsb-2"},
    ]

    monkeypatch.setattr(
        "opensandbox_server.services.fast_sandbox.service.sandbox_from_cr",
        lambda cr: cr["id"],
    )

    set_current_tenant(None)
    set_admin_context(True)
    try:
        result = service.list_sandbox_objects()
    finally:
        set_admin_context(False)

    assert result == ["fsb-1", "fsb-2"]
    service._cr_reader.list_all_namespaces.assert_called_once_with()
    service._cr_reader.list.assert_not_called()


def test_fsb_list_sandbox_objects_admin_http_provider_falls_back_on_403(
    monkeypatch, caplog
):
    service = FastSandboxService.__new__(FastSandboxService)
    service._k8s = MagicMock(namespace="default-ns")
    provider = MagicMock()
    provider.supports_enumeration = False
    provider.list_tenants.return_value = [
        TenantEntry(name="team-a", namespace="ns-a", api_keys=("ka",)),
    ]
    service._tenant_provider = provider
    service._cr_reader = MagicMock()
    service._cr_reader.list_all_namespaces.side_effect = ApiException(status=403)
    service._cr_reader.list.side_effect = lambda ns, **_: [{"id": f"fsb-{ns}"}]

    monkeypatch.setattr(
        "opensandbox_server.services.fast_sandbox.service.sandbox_from_cr",
        lambda cr: cr["id"],
    )

    fsb_logger = logging.getLogger("opensandbox_server.services.fast_sandbox.service")
    fsb_logger.addHandler(caplog.handler)
    set_current_tenant(None)
    set_admin_context(True)
    try:
        with caplog.at_level(
            logging.WARNING, logger="opensandbox_server.services.fast_sandbox.service"
        ):
            result = service.list_sandbox_objects()
    finally:
        fsb_logger.removeHandler(caplog.handler)
        set_admin_context(False)

    assert result == ["fsb-default-ns", "fsb-ns-a"]
    assert any("HTTP 403" in record.getMessage() for record in caplog.records)


def test_sandbox_cr_reader_list_all_namespaces_behavior():
    from fastapi import HTTPException

    from opensandbox_server.services.fast_sandbox.cr_reader import (
        GROUP,
        PLURAL,
        VERSION,
        SandboxCRReader,
    )

    k8s_client = MagicMock()
    k8s_client.list_custom_objects_all_namespaces.return_value = [
        {"metadata": {"name": "fsb-alpha", "namespace": "ns-a"}},
        {"metadata": {"name": "other-cr", "namespace": "ns-b"}},
        {"metadata": {"name": "fsb-beta", "namespace": "ns-b"}},
    ]
    reader = SandboxCRReader(KubernetesRuntimeConfig(namespace="default-ns"), client=k8s_client)

    items = reader.list_all_namespaces()
    assert [item["metadata"]["name"] for item in items] == ["fsb-alpha", "fsb-beta"]
    k8s_client.list_custom_objects_all_namespaces.assert_called_once_with(
        GROUP, VERSION, PLURAL
    )

    k8s_client.list_custom_objects_all_namespaces.side_effect = ApiException(status=404)
    assert reader.list_all_namespaces() == []

    k8s_client.list_custom_objects_all_namespaces.side_effect = ApiException(status=403)
    with pytest.raises(ApiException) as exc_info:
        reader.list_all_namespaces()
    assert exc_info.value.status == 403

    k8s_client.list_custom_objects_all_namespaces.side_effect = ApiException(status=500)
    with pytest.raises(HTTPException) as http_exc:
        reader.list_all_namespaces()
    assert http_exc.value.status_code == 503


def test_fsb_get_sandbox_and_diagnostics_admin_http_provider_discover_uncached_namespace(
    monkeypatch,
):
    from fastapi import HTTPException

    from opensandbox_server.services.fast_sandbox.fastpath_client import FastPathNotFound
    from opensandbox_server.services.fast_sandbox.generated import fastpath_pb2 as pb2

    service = FastSandboxService.__new__(FastSandboxService)
    service._k8s = MagicMock(namespace="default-ns")
    provider = MagicMock()
    provider.supports_enumeration = False
    provider.list_tenants.return_value = []  # uncached after server restart
    service._tenant_provider = provider
    service._cr_reader = MagicMock()
    service._cr_reader.get.side_effect = HTTPException(status_code=404, detail="not found")
    service._cr_reader.list_all_namespaces.return_value = [
        {"metadata": {"name": "fsb-uncached", "namespace": "ns-unseen"}},
    ]
    service._fastpath = MagicMock()
    service._fastpath.get_sandbox.side_effect = FastPathNotFound("NOT_FOUND", "not found")
    diag_resp = MagicMock()
    diag_resp.events = []
    diag_resp.sandbox.runtime.state = pb2.RUNTIME_STATE_UNSPECIFIED
    diag_resp.sandbox.data_plane.state = pb2.DATA_PLANE_STATE_UNSPECIFIED
    diag_resp.assignment_state = "ASSIGNED"
    service._fastpath.get_sandbox_diagnostics.return_value = diag_resp

    monkeypatch.setattr(
        "opensandbox_server.services.fast_sandbox.service.sandbox_from_cr",
        lambda cr: cr["metadata"]["name"],
    )

    set_current_tenant(None)
    set_admin_context(True)
    try:
        assert service.get_sandbox("fsb-uncached") == "fsb-uncached"
        diag = service._lifecycle_diagnostics("fsb-uncached", "events", "events", limit=5)
        assert diag.sandbox_id == "fsb-uncached"
    finally:
        set_admin_context(False)

    service._fastpath.get_sandbox_diagnostics.assert_called_once_with(
        "ns-unseen", "fsb-uncached", 5
    )


def test_fsb_lifecycle_diagnostics_admin_resolves_tenant_namespace():
    from opensandbox_server.services.fast_sandbox.generated import fastpath_pb2 as pb2

    service = FastSandboxService.__new__(FastSandboxService)
    service._k8s = MagicMock(namespace="default-ns")
    provider = MagicMock()
    provider.list_tenants.return_value = [
        TenantEntry(name="team-b", namespace="ns-b", api_keys=("kb",)),
    ]
    service._tenant_provider = provider
    service._fastpath = MagicMock()

    from opensandbox_server.services.fast_sandbox.fastpath_client import FastPathNotFound

    def fake_get_sandbox(ns: str, sandbox_id: str):
        if ns == "ns-b" and sandbox_id == "fsb-b1":
            return MagicMock()
        raise FastPathNotFound("NOT_FOUND", "not found")

    service._fastpath.get_sandbox.side_effect = fake_get_sandbox
    diag_resp = MagicMock()
    diag_resp.events = []
    diag_resp.sandbox.runtime.state = pb2.RUNTIME_STATE_UNSPECIFIED
    diag_resp.sandbox.data_plane.state = pb2.DATA_PLANE_STATE_UNSPECIFIED
    diag_resp.assignment_state = "ASSIGNED"
    service._fastpath.get_sandbox_diagnostics.return_value = diag_resp

    set_current_tenant(None)
    set_admin_context(True)
    try:
        result = service._lifecycle_diagnostics("fsb-b1", "events", "events", limit=10)
    finally:
        set_admin_context(False)

    assert result.sandbox_id == "fsb-b1"
    service._fastpath.get_sandbox_diagnostics.assert_called_once_with("ns-b", "fsb-b1", 10)


def test_admin_key_denied_on_data_plane_routes_under_root_path_submount():
    """Submounted apps (root_path='/control' or parent app.mount) must still deny admin data-plane routes."""
    cfg = _multi_tenant_app_config(admin_api_keys=["admin-secret-key-1"])
    tenant_a = TenantEntry(name="team-a", namespace="ns-a", api_keys=("tenant-a-key",))
    provider = MagicMock()
    provider.lookup.side_effect = lambda key: tenant_a if key == "tenant-a-key" else None

    def build_subapp(root_path: str = "") -> FastAPI:
        subapp = FastAPI(root_path=root_path)
        subapp.add_middleware(AuthMiddleware, config=cfg, tenant_provider=provider)

        @subapp.get("/v1/sandboxes")
        async def list_sandboxes():
            return {"ok": True}

        @subapp.get("/v1/sandboxes/{sandbox_id}/endpoints/{port}")
        async def get_endpoint(sandbox_id: str, port: int):
            return {"endpoint": f"{sandbox_id}:{port}"}

        @subapp.get("/v1/sandboxes/{sandbox_id}/proxy/{port}/{rest:path}")
        async def proxy_route(sandbox_id: str, port: str, rest: str):
            return {"sandbox_id": sandbox_id, "port": port, "rest": rest}

        return subapp

    # Case 1: Starlette/FastAPI parent app mounting subapp at /control
    parent = FastAPI()
    parent.mount("/control", build_subapp())
    parent_client = TestClient(parent)

    for path in (
        "/control/v1/sandboxes/sbx-1/endpoints/44772",
        "/control/v1/sandboxes/sbx-1/proxy/8080/health",
        "/control/v1/sandboxes/sbx-1/proxy/+8080/health",
    ):
        resp = parent_client.get(path, headers={SANDBOX_API_KEY_HEADER: "admin-secret-key-1"})
        assert resp.status_code == 403, f"expected 403 for mounted path {path}, got {resp.status_code}"
        assert resp.json()["code"] == ADMIN_READ_ONLY_ERROR_CODE

    # Admin read-only control-plane listing and tenant endpoint resolution still succeed
    assert (
        parent_client.get(
            "/control/v1/sandboxes", headers={SANDBOX_API_KEY_HEADER: "admin-secret-key-1"}
        ).status_code
        == 200
    )
    assert (
        parent_client.get(
            "/control/v1/sandboxes/sbx-1/endpoints/44772",
            headers={SANDBOX_API_KEY_HEADER: "tenant-a-key"},
        ).status_code
        == 200
    )

    # Case 2: Uvicorn --root-path /control where proxy stripped prefix before forwarding
    uvicorn_client = TestClient(build_subapp(root_path="/control"), root_path="/control")
    resp = uvicorn_client.get(
        "/v1/sandboxes/sbx-1/endpoints/44772",
        headers={SANDBOX_API_KEY_HEADER: "admin-secret-key-1"},
    )
    assert resp.status_code == 403
    assert resp.json()["code"] == ADMIN_READ_ONLY_ERROR_CODE


def test_sandbox_cr_reader_list_and_get_ignore_forbidden_option():
    from fastapi import HTTPException

    from opensandbox_server.services.fast_sandbox.cr_reader import SandboxCRReader

    k8s_client = MagicMock()
    reader = SandboxCRReader(KubernetesRuntimeConfig(namespace="default-ns"), client=k8s_client)

    # Default (tenant) mode: 403 still raises 503
    k8s_client.list_custom_objects.side_effect = ApiException(status=403)
    with pytest.raises(HTTPException) as list_exc:
        reader.list("default-ns")
    assert list_exc.value.status_code == 503

    # Admin fallback mode: 403 returns [] instead of aborting aggregation
    assert reader.list("default-ns", ignore_forbidden=True) == []

    # Non-403 server errors still surface as 503 even with ignore_forbidden=True
    k8s_client.list_custom_objects.side_effect = ApiException(status=500)
    with pytest.raises(HTTPException) as list_500:
        reader.list("default-ns", ignore_forbidden=True)
    assert list_500.value.status_code == 503

    # Single-CR lookup: default raises 503 on 403, ignore_forbidden=True maps 403 to 404
    k8s_client.get_custom_object.side_effect = ApiException(status=403)
    with pytest.raises(HTTPException) as get_exc:
        reader.get("default-ns", "fsb-1")
    assert get_exc.value.status_code == 503

    with pytest.raises(HTTPException) as get_ignored_exc:
        reader.get("default-ns", "fsb-1", ignore_forbidden=True)
    assert get_ignored_exc.value.status_code == 404


def test_fsb_admin_fallback_skips_forbidden_default_namespace(monkeypatch):
    from opensandbox_server.services.fast_sandbox.cr_reader import SandboxCRReader

    k8s_client = MagicMock()
    k8s_client.list_custom_objects_all_namespaces.side_effect = ApiException(status=403)

    def fake_list_custom_objects(_group, _version, ns, _plural, ignore_not_found=False):
        if ns == "default-ns":
            raise ApiException(status=403)
        if ns == "ns-a":
            return [{"metadata": {"name": "fsb-a1", "namespace": "ns-a"}}]
        return []

    def fake_get_custom_object(_group, _version, ns, _plural, name):
        if ns == "default-ns":
            raise ApiException(status=403)
        if ns == "ns-a" and name == "fsb-a1":
            return {"metadata": {"name": "fsb-a1", "namespace": "ns-a"}}
        return None

    k8s_client.list_custom_objects.side_effect = fake_list_custom_objects
    k8s_client.get_custom_object.side_effect = fake_get_custom_object

    service = FastSandboxService.__new__(FastSandboxService)
    service._k8s = MagicMock(namespace="default-ns")
    provider = MagicMock()
    provider.supports_enumeration = False
    provider.list_tenants.return_value = [
        TenantEntry(name="team-a", namespace="ns-a", api_keys=("ka",)),
    ]
    service._tenant_provider = provider
    service._cr_reader = SandboxCRReader(
        KubernetesRuntimeConfig(namespace="default-ns"), client=k8s_client
    )

    monkeypatch.setattr(
        "opensandbox_server.services.fast_sandbox.service.sandbox_from_cr",
        lambda cr: cr["metadata"]["name"],
    )

    set_current_tenant(None)
    set_admin_context(True)
    try:
        listed = service.list_sandbox_objects()
        fetched = service._get_cr("fsb-a1")
    finally:
        set_admin_context(False)

    assert listed == ["fsb-a1"]
    assert fetched["metadata"]["namespace"] == "ns-a"


def test_k8s_admin_get_sandbox_and_diagnostics_skip_forbidden_default_namespace():
    from fastapi import HTTPException

    from opensandbox_server.tenants.context import reset_resolved_sandbox_ns

    service = KubernetesSandboxService.__new__(KubernetesSandboxService)
    service.namespace = "default-ns"
    service._cluster_lookup_forbidden_monotonic = None
    provider = MagicMock()
    provider.list_tenants.return_value = [
        TenantEntry(name="team-a", namespace="ns-a", api_keys=("ka",)),
    ]
    service._tenant_provider = provider

    workload_a1 = {
        "metadata": {
            "name": "sbx-a1",
            "uid": "uid-a1",
            "namespace": "ns-a",
            "labels": {
                SANDBOX_ID_LABEL: "sbx-a1",
                SANDBOX_TENANT_LABEL: "team-a",
            },
            "creationTimestamp": "2026-12-22T00:00:00Z",
        },
        "spec": {},
        "status": {},
    }

    def fake_get_workload(sandbox_id: str, namespace: str):
        if namespace == "default-ns":
            raise ApiException(status=403)
        if namespace == "ns-a" and sandbox_id == "sbx-a1":
            return workload_a1
        return None

    wp = MagicMock()
    wp.get_workload.side_effect = fake_get_workload
    wp.list_workloads_all_namespaces.side_effect = ApiException(status=403)
    wp.get_status.return_value = {
        "state": "Running",
        "reason": "READY",
        "message": "ok",
        "last_transition_at": datetime(2026, 12, 22, tzinfo=timezone.utc),
    }
    wp.get_expiration.return_value = None
    wp.get_allocated_pod_names.return_value = []
    service.workload_provider = wp

    pod_a1 = MagicMock()
    pod_a1.metadata.name = "pod-sbx-a1"
    pod_a1.metadata.namespace = "ns-a"
    k8s_client = MagicMock()
    k8s_client.list_pods.side_effect = lambda namespace, label_selector: (
        [pod_a1] if namespace == "ns-a" else []
    )
    service.k8s_client = k8s_client

    reset_resolved_sandbox_ns()
    set_current_tenant(None)
    set_admin_context(True)
    try:
        sbx = service.get_sandbox("sbx-a1")
        assert sbx.id == "sbx-a1"

        reset_resolved_sandbox_ns()
        diag_ctx = service.get_sandbox_diagnostic_context("sbx-a1")
        assert diag_ctx.backend_identifiers["namespace"] == "ns-a"

        reset_resolved_sandbox_ns()
        pod = service._find_pod_for_sandbox("sbx-a1")
        assert pod.metadata.namespace == "ns-a"

        # Nonexistent sandbox returns 404 instead of falling back to forbidden default-ns -> 500
        reset_resolved_sandbox_ns()
        with pytest.raises(HTTPException) as not_found_exc:
            service.get_sandbox("sbx-missing")
        assert not_found_exc.value.status_code == 404

        reset_resolved_sandbox_ns()
        with pytest.raises(HTTPException) as diag_not_found_exc:
            service.get_sandbox_diagnostic_context("sbx-missing")
        assert diag_not_found_exc.value.status_code == 404

        # Non-403/404 API errors on default-ns still surface as 500
        wp.get_workload.side_effect = ApiException(status=500)
        reset_resolved_sandbox_ns()
        with pytest.raises(HTTPException) as server_err_exc:
            service.get_sandbox("sbx-a1")
        assert server_err_exc.value.status_code == 500
    finally:
        set_admin_context(False)
        reset_resolved_sandbox_ns()

    # Non-admin lookup keeps existing behavior and propagates default-ns 403
    wp.get_workload.side_effect = fake_get_workload
    set_current_tenant(None)
    set_admin_context(False)
    with pytest.raises(HTTPException) as non_admin_exc:
        service.get_sandbox("sbx-a1")
    assert non_admin_exc.value.status_code == 500
