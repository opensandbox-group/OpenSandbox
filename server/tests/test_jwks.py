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

from cryptography.hazmat.primitives.asymmetric import ec
from cryptography.hazmat.primitives.serialization import Encoding, PublicFormat
from fastapi import FastAPI
from fastapi.testclient import TestClient

from opensandbox_server.api.jwks import router as jwks_router
from opensandbox_server.config import AppConfig, RuntimeConfig, ServerConfig
from opensandbox_server.middleware.auth import AuthMiddleware
from opensandbox_server.services.egress_signing import generate_sidecar_signing_material
from opensandbox_server.services.jwks import JWKSBackendError, JWKSService


def _pool_secret_data(kid: str) -> dict[str, bytes]:
    priv = ec.generate_private_key(ec.SECP521R1())
    pub_pem = priv.public_key().public_bytes(Encoding.PEM, PublicFormat.SubjectPublicKeyInfo)
    return {"kid": kid.encode("ascii"), "signing.pub": pub_pem}


def _make_app(jwks_service: JWKSService | None, *, api_key: str = "secret-key") -> FastAPI:
    app = FastAPI()
    app.state.jwks_service = jwks_service
    app.add_middleware(
        AuthMiddleware,
        config=AppConfig(
            server=ServerConfig(api_key=api_key),
            runtime=RuntimeConfig(type="docker", execd_image="execd:test"),
        ),
    )
    app.include_router(jwks_router)
    app.include_router(jwks_router, prefix="/v1")
    return app


def test_jwks_endpoint_returns_rfc7517_shape_for_pool_and_sidecar():
    pool_kid = "pool.team.a.v2"
    pool_secret = _pool_secret_data(pool_kid)
    sidecar = generate_sidecar_signing_material("sbx-1", scope="tenant-a")

    sidecar_calls: list[tuple[str, str, str]] = []

    def sidecar_reader(scope: str, sandbox_id: str, kid: str):
        sidecar_calls.append((scope, sandbox_id, kid))
        if scope == "tenant-a" and sandbox_id == "sbx-1" and kid == sidecar.kid:
            return sidecar.jwk
        return None

    svc = JWKSService(
        secret_names=["opensandbox-egress-signing-team-a-v2"],
        reader=lambda name: pool_secret if name == "opensandbox-egress-signing-team-a-v2" else None,
        sidecar_reader=sidecar_reader,
    )
    client = TestClient(_make_app(svc))

    # Pool kid returns {"keys": [<EC P-521 JWK>]} without API key.
    resp = client.get(f"/v1/credential-vault/jwks/{pool_kid}")
    assert resp.status_code == 200
    body = resp.json()
    assert "keys" in body and len(body["keys"]) == 1
    assert body["keys"][0]["kty"] == "EC"
    assert body["keys"][0]["crv"] == "P-521"
    assert body["keys"][0]["alg"] == "ES512"
    assert body["keys"][0]["kid"] == pool_kid
    assert "d" not in body["keys"][0]
    assert sidecar_calls == []  # pool lookup never falls through to sidecar

    # Sidecar kid routes O(1) via (scope, sandbox_id, kid).
    resp = client.get(f"/credential-vault/jwks/{sidecar.kid}")
    assert resp.status_code == 200
    assert resp.json() == {"keys": [sidecar.jwk]}
    assert sidecar_calls == [("tenant-a", "sbx-1", sidecar.kid)]

    # Unknown valid sidecar kid answers 404.
    resp = client.get("/credential-vault/jwks/sbx.tenant-a.missing.a1b2c3d4")
    assert resp.status_code == 404

    # Invalidation drops rotated incarnation immediately.
    svc.invalidate_sandbox("sbx-1")
    sidecar_calls.clear()
    resp = client.get(f"/credential-vault/jwks/{sidecar.kid}")
    assert resp.status_code == 200
    assert len(sidecar_calls) == 1


def test_auth_middleware_strict_jwks_exemption():
    svc = JWKSService(secret_names=[], reader=lambda _n: None)
    client = TestClient(_make_app(svc, api_key="secret-key"))

    # Valid kid on GET is exempt from API key auth (reaches route -> 404).
    assert client.get("/credential-vault/jwks/pool.pool-a.v1").status_code == 404
    assert client.get("/v1/credential-vault/jwks/pool.team.a.v2").status_code == 404

    # Non-GET, malformed kids, traversal, encoded slashes, extra segments MUST require auth -> 401.
    assert client.post("/credential-vault/jwks/pool.pool-a.v1").status_code == 401
    assert client.get("/credential-vault/jwks/pool-a:v1").status_code == 401
    assert client.get("/credential-vault/jwks/pool.team..a.v1").status_code == 401
    assert client.get("/credential-vault/jwks/pool.pool-a.v1/extra").status_code == 401
    assert client.get("/credential-vault/jwks/..%2Fsandboxes").status_code == 401
    assert client.get("/credential-vault/jwks/pool.a%2fb.v1").status_code == 401


def test_jwks_transient_failure_returns_503_and_unconfigured_returns_501():
    # Unconfigured returns 501.
    client_unconfigured = TestClient(_make_app(None))
    assert client_unconfigured.get("/credential-vault/jwks/pool.pool-a.v1").status_code == 501

    # Cold-start transient failure returns 503 (never false 404).
    def broken_reader(_name: str):
        raise RuntimeError("apiserver unreachable")

    svc = JWKSService(secret_names=["s1"], reader=broken_reader)
    client = TestClient(_make_app(svc))
    resp = client.get("/credential-vault/jwks/pool.pool-a.v1")
    assert resp.status_code == 503

    # Sidecar transient failure also returns 503.
    def broken_sidecar(_scope: str, _sbx: str, _kid: str):
        raise JWKSBackendError("timeout")

    svc2 = JWKSService(secret_names=[], reader=lambda _n: None, sidecar_reader=broken_sidecar)
    client2 = TestClient(_make_app(svc2))
    resp2 = client2.get("/credential-vault/jwks/sbx.default.sbx1.a1b2c3d4")
    assert resp2.status_code == 503


def test_k8s_sidecar_jwks_lookup_is_o1_scoped_never_cluster_wide():
    from unittest.mock import MagicMock

    from opensandbox_server.services.constants import EGRESS_SIGNING_JWK_ANNOTATION
    from opensandbox_server.services.k8s.kubernetes_service import KubernetesSandboxService

    material = generate_sidecar_signing_material("sbx-1", scope="tenant-a")
    service = KubernetesSandboxService.__new__(KubernetesSandboxService)
    service.namespace = "default"
    tenant = MagicMock()
    tenant.namespace = "tenant-a"
    tenant_provider = MagicMock()
    tenant_provider.list_tenants.return_value = [tenant]
    service._tenant_provider = tenant_provider
    provider = MagicMock()
    provider.get_workload.return_value = {
        "metadata": {"annotations": {EGRESS_SIGNING_JWK_ANNOTATION: material.jwk_json}}
    }
    service.workload_provider = provider

    # Matching namespace + sandbox_id + incarnation succeeds via O(1) get_workload.
    jwk = service.get_egress_signing_jwk("tenant-a", "sbx-1", material.kid)
    assert jwk == material.jwk
    provider.get_workload.assert_called_once_with(
        sandbox_id="sbx-1",
        namespace="tenant-a",
        allow_informer_start=False,
    )
    provider.list_workloads_all_namespaces.assert_not_called()

    # Unknown namespace rejected locally without touching K8s.
    provider.get_workload.reset_mock()
    assert service.get_egress_signing_jwk("kube-system", "sbx-1", "sbx.kube-system.sbx-1.a1b2c3d4") is None
    provider.get_workload.assert_not_called()
    provider.list_workloads_all_namespaces.assert_not_called()

    # Stale incarnation returns None (404).
    assert service.get_egress_signing_jwk("tenant-a", "sbx-1", "sbx.tenant-a.sbx-1.deadbeef") is None

    # Enumerable tenant provider failure raises JWKSBackendError (HTTP 503, never false 404).
    import pytest

    tenant_provider.list_tenants.side_effect = RuntimeError("configmap read failed")
    with pytest.raises(JWKSBackendError, match="enumerate tenant namespaces"):
        service.get_egress_signing_jwk("tenant-a", "sbx-1", material.kid)


def test_k8s_sidecar_jwks_lookup_supports_non_enumerable_http_tenant_provider():
    from unittest.mock import MagicMock

    from opensandbox_server.services.constants import (
        EGRESS_SIGNING_JWK_ANNOTATION,
        SANDBOX_TENANT_LABEL,
    )
    from opensandbox_server.services.k8s.kubernetes_service import KubernetesSandboxService

    material = generate_sidecar_signing_material("sbx-http-1", scope="tenant-cold")
    service = KubernetesSandboxService.__new__(KubernetesSandboxService)
    service.namespace = "default"
    http_provider = MagicMock()
    http_provider.supports_enumeration = False
    http_provider.list_tenants.return_value = []  # cold replica has not seen this tenant yet
    service._tenant_provider = http_provider

    provider = MagicMock()
    provider.get_workload.return_value = {
        "metadata": {
            "labels": {SANDBOX_TENANT_LABEL: "team-cold"},
            "annotations": {EGRESS_SIGNING_JWK_ANNOTATION: material.jwk_json},
        }
    }
    service.workload_provider = provider

    # Cold replica resolves tenant-cold directly via O(1) get_workload without false 404.
    assert service.get_egress_signing_jwk("tenant-cold", "sbx-http-1", material.kid) == material.jwk
    provider.get_workload.assert_called_once_with(
        sandbox_id="sbx-http-1",
        namespace="tenant-cold",
        allow_informer_start=False,
    )
    http_provider.list_tenants.assert_not_called()

    # Reserved system namespace is still rejected without touching K8s.
    provider.get_workload.reset_mock()
    assert (
        service.get_egress_signing_jwk("kube-system", "sbx-http-1", "sbx.kube-system.sbx-http-1.a1b2c3d4")
        is None
    )
    provider.get_workload.assert_not_called()

    # Non-default namespace workload without SANDBOX_TENANT_LABEL is rejected.
    provider.get_workload.return_value = {
        "metadata": {"annotations": {EGRESS_SIGNING_JWK_ANNOTATION: material.jwk_json}}
    }
    assert service.get_egress_signing_jwk("tenant-cold", "sbx-http-1", material.kid) is None


def test_k8s_jwks_lookup_never_spawns_informer_threads_for_arbitrary_scopes():
    import threading
    from unittest.mock import MagicMock

    from kubernetes.client import ApiException

    from opensandbox_server.services.constants import (
        EGRESS_SIGNING_JWK_ANNOTATION,
        SANDBOX_TENANT_LABEL,
    )
    from opensandbox_server.services.k8s.agent_sandbox_provider import AgentSandboxProvider
    from opensandbox_server.services.k8s.batchsandbox_provider import BatchSandboxProvider
    from opensandbox_server.services.k8s.client import K8sClient
    from opensandbox_server.services.k8s.kubernetes_service import KubernetesSandboxService

    k8s_client = K8sClient.__new__(K8sClient)
    k8s_client._informers_lock = threading.Lock()
    k8s_client._informers = {}
    k8s_client._read_limiter = None
    custom_api = MagicMock()
    custom_api.get_namespaced_custom_object.side_effect = ApiException(status=404, reason="Not Found")
    k8s_client.get_custom_objects_api = MagicMock(return_value=custom_api)
    k8s_client._get_informer = MagicMock(side_effect=AssertionError("must never spawn informer"))

    http_provider = MagicMock()
    http_provider.supports_enumeration = False

    # 1. BatchSandboxProvider: arbitrary attacker scopes never spawn any informer.
    bs_provider = BatchSandboxProvider.__new__(BatchSandboxProvider)
    bs_provider.k8s_client = k8s_client
    bs_provider.group = "sandbox.opensandbox.io"
    bs_provider.version = "v1alpha1"
    bs_provider.plural = "batchsandboxes"

    svc = KubernetesSandboxService.__new__(KubernetesSandboxService)
    svc.namespace = "default"
    svc._tenant_provider = http_provider
    svc.workload_provider = bs_provider

    for idx in range(5):
        ns = f"attacker-ns-{idx}"
        assert svc.get_egress_signing_jwk(ns, "sbx1", f"sbx.{ns}.sbx1.a1b2c3d4") is None
    assert k8s_client._informers == {}
    k8s_client._get_informer.assert_not_called()

    # 2. If an informer for a real namespace is ALREADY running & synced, it is reused without API call.
    material = generate_sidecar_signing_material("sbx-cached", scope="tenant-live")
    synced_informer = MagicMock()
    synced_informer.get_if_synced.return_value = {
        "metadata": {
            "labels": {SANDBOX_TENANT_LABEL: "team-live"},
            "annotations": {EGRESS_SIGNING_JWK_ANNOTATION: material.jwk_json},
        }
    }
    k8s_client._informers[("sandbox.opensandbox.io", "v1alpha1", "batchsandboxes", "tenant-live")] = (
        synced_informer
    )
    custom_api.get_namespaced_custom_object.reset_mock()
    assert svc.get_egress_signing_jwk("tenant-live", "sbx-cached", material.kid) == material.jwk
    custom_api.get_namespaced_custom_object.assert_not_called()
    k8s_client._get_informer.assert_not_called()

    # 3. AgentSandboxProvider also never spawns informers on unauthenticated JWKS lookups.
    as_provider = AgentSandboxProvider.__new__(AgentSandboxProvider)
    as_provider.k8s_client = k8s_client
    as_provider.group = "agents.x-k8s.io"
    as_provider.version = "v1alpha1"
    as_provider.plural = "sandboxes"
    svc.workload_provider = as_provider
    assert (
        svc.get_egress_signing_jwk(
            "attacker-agent-ns", "sbx1", "sbx.attacker-agent-ns.sbx1.a1b2c3d4"
        )
        is None
    )
    k8s_client._get_informer.assert_not_called()


def test_build_k8s_secret_reader_decodes_handles_404_bad_base64_and_5xx():
    import base64
    from types import SimpleNamespace
    from unittest.mock import MagicMock

    import pytest
    from kubernetes.client import ApiException

    from opensandbox_server.services.jwks import build_k8s_secret_reader

    api = MagicMock()
    reader = build_k8s_secret_reader(api, "opensandbox")

    api.read_namespaced_secret.return_value = SimpleNamespace(
        data={
            "kid": base64.b64encode(b"pool.a.v1").decode("ascii"),
            "signing.pub": base64.b64encode(b"PUBLIC-KEY").decode("ascii"),
            # Co-located private keys must never be decoded or returned by the JWKS reader.
            "signing.key": base64.b64encode(b"PRIVATE-KEY-MUST-NOT-DECODE").decode("ascii"),
        }
    )
    decoded = reader("signing-v1")
    assert decoded == {"kid": b"pool.a.v1", "signing.pub": b"PUBLIC-KEY"}
    assert "signing.key" not in decoded
    api.read_namespaced_secret.assert_called_once_with("signing-v1", "opensandbox")

    api.read_namespaced_secret.side_effect = ApiException(status=404, reason="Not Found")
    assert reader("missing") is None

    api.read_namespaced_secret.side_effect = None
    api.read_namespaced_secret.return_value = SimpleNamespace(data={"kid": "!!!not-base64!!!"})
    assert reader("corrupt") == {}

    api.read_namespaced_secret.side_effect = ApiException(status=500, reason="Internal Error")
    with pytest.raises(ApiException):
        reader("broken")


def test_docker_jwks_lookup_and_delete_invalidation():
    from types import SimpleNamespace
    from unittest.mock import MagicMock

    from docker.errors import NotFound as DockerNotFound

    from opensandbox_server.services.constants import EGRESS_SIGNING_JWK_ANNOTATION
    from opensandbox_server.services.docker.docker_service import DockerSandboxService
    from opensandbox_server.services.k8s.kubernetes_service import KubernetesSandboxService

    material = generate_sidecar_signing_material("sbx-d1", scope="docker")
    docker_svc = DockerSandboxService.__new__(DockerSandboxService)
    docker_svc.docker_client = MagicMock()
    docker_svc.docker_client.containers.get.return_value = SimpleNamespace(
        attrs={"Config": {"Labels": {EGRESS_SIGNING_JWK_ANNOTATION: material.jwk_json}}}
    )

    assert docker_svc.get_egress_signing_jwk("docker", "sbx-d1", material.kid) == material.jwk
    docker_svc.docker_client.containers.get.assert_called_once_with("sandbox-egress-sbx-d1")
    assert docker_svc.get_egress_signing_jwk("default", "sbx-d1", material.kid) is None
    assert docker_svc.get_egress_signing_jwk("docker", "sbx-d1", "sbx.docker.sbx-d1.deadbeef") is None

    docker_svc.docker_client.containers.get.side_effect = DockerNotFound("missing")
    assert docker_svc.get_egress_signing_jwk("docker", "sbx-d1", material.kid) is None

    # K8s delete_sandbox invalidates JWKS cache immediately.
    k8s_svc = KubernetesSandboxService.__new__(KubernetesSandboxService)
    k8s_svc.namespace = "default"
    k8s_svc._tenant_provider = None
    k8s_svc.workload_provider = MagicMock()
    k8s_svc.k8s_client = MagicMock()
    k8s_svc.k8s_client.list_pvcs.return_value = []
    invalidated: list[str] = []
    k8s_svc.set_jwks_invalidator(invalidated.append)
    k8s_svc.delete_sandbox("sbx-k1")
    assert invalidated == ["sbx-k1"]


def test_pool_refresh_failure_serves_cached_v1_returns_503_for_v2_and_recovers():
    now_box = [100.0]
    v1_secret = _pool_secret_data("pool.pool-a.v1")
    v2_secret = _pool_secret_data("pool.pool-a.v2")
    backend_state = {"mode": "v1_only"}

    def reader(name: str):
        mode = backend_state["mode"]
        if mode == "fail":
            raise RuntimeError("transient apiserver error")
        if name == "secret-v1":
            return v1_secret
        if name == "secret-v2" and mode == "v1_and_v2":
            return v2_secret
        return None

    svc = JWKSService(
        secret_names=["secret-v2", "secret-v1"],
        reader=reader,
        cache_ttl=45.0,
        clock=lambda: now_box[0],
    )
    client = TestClient(_make_app(svc))

    # Populate cache with v1; unknown v2 is authoritatively 404 while fresh.
    assert client.get("/v1/credential-vault/jwks/pool.pool-a.v1").status_code == 200
    assert client.get("/v1/credential-vault/jwks/pool.pool-a.v2").status_code == 404

    # Cache expires and backend has a transient outage while v2 is being rolled out.
    now_box[0] += 50.0
    backend_state["mode"] = "fail"
    # Cached v1 still succeeds (stale-while-error), while unconfirmed miss v2 MUST return 503 (never 404).
    assert client.get("/v1/credential-vault/jwks/pool.pool-a.v1").status_code == 200
    assert client.get("/v1/credential-vault/jwks/pool.pool-a.v2").status_code == 503

    # Backend recovers 1 second later -> _refreshed_at was not advanced, so v2 resolves immediately.
    now_box[0] += 1.0
    backend_state["mode"] = "v1_and_v2"
    resp_v2 = client.get("/v1/credential-vault/jwks/pool.pool-a.v2")
    assert resp_v2.status_code == 200
    assert resp_v2.json()["keys"][0]["kid"] == "pool.pool-a.v2"


def test_sidecar_invalidation_during_inflight_lookup_does_not_resurrect_stale_entry():
    import threading

    material = generate_sidecar_signing_material("sbx-race", scope="tenant-a")
    started = threading.Event()
    release = threading.Event()
    calls = 0
    retired = False

    def sidecar_reader(_scope: str, _sbx: str, _kid: str):
        nonlocal calls
        calls += 1
        if calls == 1:
            started.set()
            assert release.wait(timeout=5.0)
            # Snapshot read before deletion/rotation completed.
            return material.jwk
        return None if retired else material.jwk

    svc = JWKSService(
        secret_names=[],
        reader=lambda _n: None,
        sidecar_reader=sidecar_reader,
    )

    result_box: list[dict | None] = []
    t = threading.Thread(target=lambda: result_box.append(svc.get(material.kid)))
    t.start()
    assert started.wait(timeout=5.0)

    # Sandbox is deleted while the lookup is in flight.
    retired = True
    svc.invalidate_sandbox("sbx-race")

    release.set()
    t.join(timeout=5.0)
    assert not t.is_alive()

    # The stale pre-invalidation JWK must not remain cached.
    assert svc.get(material.kid) is None
    assert calls == 2


def test_sidecar_invalidate_kid_during_inflight_miss_does_not_cache_stale_404():
    import threading

    material = generate_sidecar_signing_material("sbx-resume", scope="tenant-a")
    started = threading.Event()
    release = threading.Event()
    calls = 0
    ready = False

    def sidecar_reader(_scope: str, _sbx: str, _kid: str):
        nonlocal calls
        calls += 1
        if calls == 1:
            started.set()
            assert release.wait(timeout=5.0)
            return None
        return material.jwk if ready else None

    svc = JWKSService(
        secret_names=[],
        reader=lambda _n: None,
        sidecar_reader=sidecar_reader,
    )

    t = threading.Thread(target=lambda: svc.get(material.kid))
    t.start()
    assert started.wait(timeout=5.0)

    # New incarnation becomes active and invalidates the kid while the negative read is in flight.
    ready = True
    svc.invalidate_kid(material.kid)

    release.set()
    t.join(timeout=5.0)
    assert not t.is_alive()

    # Next lookup must observe the new JWK immediately instead of a cached 404.
    assert svc.get(material.kid) == material.jwk
    assert calls == 2


def test_sidecar_set_reader_during_inflight_lookup_does_not_poison_new_reader():
    import threading

    material = generate_sidecar_signing_material("sbx-swap", scope="tenant-a")
    started = threading.Event()
    release = threading.Event()
    new_reader_calls = 0

    def old_reader(_scope: str, _sbx: str, _kid: str):
        started.set()
        assert release.wait(timeout=5.0)
        return None

    def new_reader(_scope: str, _sbx: str, _kid: str):
        nonlocal new_reader_calls
        new_reader_calls += 1
        return material.jwk

    svc = JWKSService(
        secret_names=[],
        reader=lambda _n: None,
        sidecar_reader=old_reader,
    )

    t = threading.Thread(target=lambda: svc.get(material.kid))
    t.start()
    assert started.wait(timeout=5.0)

    svc.set_sidecar_reader(new_reader)

    release.set()
    t.join(timeout=5.0)
    assert not t.is_alive()

    assert svc.get(material.kid) == material.jwk
    assert new_reader_calls == 1


def test_sidecar_singleflight_preserved_across_waiters_and_refreshes_clock():
    import threading

    material = generate_sidecar_signing_material("sbx-sf", scope="tenant-a")
    now_box = [100.0]

    first_started = threading.Event()
    first_release = threading.Event()
    second_started = threading.Event()
    second_release = threading.Event()

    state_lock = threading.Lock()
    calls = 0
    active_calls = 0
    max_active_calls = 0

    def sidecar_reader(_scope: str, _sbx: str, _kid: str):
        nonlocal calls, active_calls, max_active_calls
        with state_lock:
            calls += 1
            call_num = calls
            active_calls += 1
            max_active_calls = max(max_active_calls, active_calls)
        try:
            if call_num == 1:
                first_started.set()
                assert first_release.wait(timeout=5.0)
                raise JWKSBackendError("transient error")
            if call_num == 2:
                second_started.set()
                assert second_release.wait(timeout=5.0)
                # Advance clock during the RPC to verify cache timestamp uses completion time.
                now_box[0] = 120.0
                return material.jwk
            return material.jwk
        finally:
            with state_lock:
                active_calls -= 1

    svc = JWKSService(
        secret_names=[],
        reader=lambda _n: None,
        cache_ttl=45.0,
        clock=lambda: now_box[0],
        sidecar_reader=sidecar_reader,
    )

    errors: list[Exception] = []
    results: list[dict | None] = []

    def run_first():
        try:
            svc.get(material.kid)
        except JWKSBackendError as exc:
            errors.append(exc)

    def run_waiter():
        results.append(svc.get(material.kid))

    t1 = threading.Thread(target=run_first)
    t1.start()
    assert first_started.wait(timeout=5.0)

    # Queue t2 behind t1 on the same flight lock.
    t2 = threading.Thread(target=run_waiter)
    t2.start()
    import time

    deadline = time.monotonic() + 5.0
    while time.monotonic() < deadline:
        flight = svc._sidecar_flights.get(material.kid)
        if flight is not None and flight.waiters >= 2:
            break
        time.sleep(0.005)
    assert svc._sidecar_flights[material.kid].waiters == 2
    # Give t2 a moment to block on flight.lock after incrementing waiters.
    time.sleep(0.02)

    # Release t1 (fails with JWKSBackendError); t2 now enters sidecar_reader.
    first_release.set()
    t1.join(timeout=5.0)
    assert len(errors) == 1
    assert second_started.wait(timeout=5.0)

    # While t2 is in flight, start t3 for the same kid: it must serialize behind t2,
    # not start a concurrent backend read.
    t3 = threading.Thread(target=run_waiter)
    t3.start()
    deadline = time.monotonic() + 5.0
    while time.monotonic() < deadline:
        flight = svc._sidecar_flights.get(material.kid)
        if flight is not None and flight.waiters >= 2:
            break
        time.sleep(0.005)
    assert svc._sidecar_flights[material.kid].waiters == 2
    time.sleep(0.02)

    second_release.set()
    t2.join(timeout=5.0)
    t3.join(timeout=5.0)

    assert max_active_calls == 1
    assert calls == 2
    assert results == [material.jwk, material.jwk]
    assert svc._sidecar_flights == {}

    # Cached at t=120 with TTL=45 -> still fresh at t=160 (would have expired at t=145 if stamped at t=100).
    now_box[0] = 160.0
    assert svc.get(material.kid) == material.jwk
    assert calls == 2


def test_sidecar_waiter_queued_during_invalidation_reads_fresh_value():
    import threading
    import time

    material = generate_sidecar_signing_material("sbx-waiter", scope="tenant-a")
    first_started = threading.Event()
    first_release = threading.Event()
    calls = 0
    retired = False

    def sidecar_reader(_scope: str, _sbx: str, _kid: str):
        nonlocal calls
        calls += 1
        if calls == 1:
            first_started.set()
            assert first_release.wait(timeout=5.0)
            return material.jwk
        return None if retired else material.jwk

    svc = JWKSService(
        secret_names=[],
        reader=lambda _n: None,
        sidecar_reader=sidecar_reader,
    )

    t1_results: list[dict | None] = []
    t2_results: list[dict | None] = []

    t1 = threading.Thread(target=lambda: t1_results.append(svc.get(material.kid)))
    t1.start()
    assert first_started.wait(timeout=5.0)

    t2 = threading.Thread(target=lambda: t2_results.append(svc.get(material.kid)))
    t2.start()
    deadline = time.monotonic() + 5.0
    while time.monotonic() < deadline:
        flight = svc._sidecar_flights.get(material.kid)
        if flight is not None and flight.waiters >= 2:
            break
        time.sleep(0.005)
    assert svc._sidecar_flights[material.kid].waiters == 2

    # Invalidate while t1 is reading and t2 is waiting on the same flight.
    retired = True
    svc.invalidate_sandbox("sbx-waiter")

    first_release.set()
    t1.join(timeout=5.0)
    t2.join(timeout=5.0)

    # t1 skipped caching the invalidated result, so queued t2 performed a fresh read.
    assert t2_results == [None]
    assert calls == 2
    assert svc._sidecar_flights == {}



