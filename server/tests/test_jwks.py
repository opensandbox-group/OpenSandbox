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
    provider.get_workload.assert_called_once_with(sandbox_id="sbx-1", namespace="tenant-a")
    provider.list_workloads_all_namespaces.assert_not_called()

    # Unknown namespace rejected locally without touching K8s.
    provider.get_workload.reset_mock()
    assert service.get_egress_signing_jwk("kube-system", "sbx-1", "sbx.kube-system.sbx-1.a1b2c3d4") is None
    provider.get_workload.assert_not_called()
    provider.list_workloads_all_namespaces.assert_not_called()

    # Stale incarnation returns None (404).
    assert service.get_egress_signing_jwk("tenant-a", "sbx-1", "sbx.tenant-a.sbx-1.deadbeef") is None

