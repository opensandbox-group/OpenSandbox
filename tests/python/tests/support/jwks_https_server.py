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

"""Standalone HTTPS JWKS server harness for cross-component OSEP-0025 E2E tests.

Executed under ``server/.venv`` by ``tests/python/tests/test_resolver_auth_e2e.py``
so ``tests/python`` exercises the real ``opensandbox_server`` AuthMiddleware,
JWKSService, key provisioning, Docker tar archive builder, and rotation patch
builder across real process and TLS boundaries without adding server
dependencies to ``tests/python/pyproject.toml``.
"""

from __future__ import annotations

import argparse
import base64
import threading
from typing import Any

import uvicorn
from fastapi import FastAPI, HTTPException, Request
from opensandbox_server.api.jwks import router as jwks_router
from opensandbox_server.config import AppConfig, RuntimeConfig, ServerConfig
from opensandbox_server.middleware.auth import AuthMiddleware
from opensandbox_server.services.constants import (
    EGRESS_SIGNING_JWK_ANNOTATION,
    EGRESS_SIGNING_KEY_MOUNT_PATH,
    OPENSANDBOX_EGRESS_RESOLVER_SIGNING_KEY_DIR,
    OPENSANDBOX_EGRESS_RESOLVER_SIGNING_KID,
)
from opensandbox_server.services.egress_signing import (
    build_docker_signing_key_archive,
    generate_sidecar_signing_material,
    parse_recorded_jwk,
)
from opensandbox_server.services.jwks import JWKSService
from opensandbox_server.services.k8s.egress_helper import (
    build_egress_signing_rotation_patch,
)


def create_app(*, api_key: str) -> FastAPI:
    lock = threading.Lock()
    sidecar_workloads: dict[tuple[str, str], dict[str, Any]] = {}
    pool_secrets: dict[str, dict[str, bytes]] = {}
    pool_secret_names: list[str] = []

    def read_pool_secret(name: str) -> dict[str, bytes] | None:
        with lock:
            return pool_secrets.get(name)

    def read_sidecar_jwk(scope: str, sandbox_id: str, kid: str) -> dict[str, Any] | None:
        with lock:
            workload = sidecar_workloads.get((scope, sandbox_id))
        if not workload:
            return None
        raw = (workload.get("metadata") or {}).get("annotations", {}).get(
            EGRESS_SIGNING_JWK_ANNOTATION
        )
        if not isinstance(raw, str):
            return None
        return parse_recorded_jwk(raw, expected_kid=kid)

    jwks_service = JWKSService(
        secret_names=[],
        reader=read_pool_secret,
        sidecar_reader=read_sidecar_jwk,
    )

    app = FastAPI()
    app.state.jwks_service = jwks_service
    app.add_middleware(
        AuthMiddleware,
        config=AppConfig(
            server=ServerConfig(api_key=api_key),
            runtime=RuntimeConfig(type="docker", execd_image="execd:test"),
        ),
    )
    app.include_router(jwks_router, prefix="/v1")

    @app.get("/health")
    def health() -> dict[str, str]:
        return {"status": "ok"}

    @app.post("/_test/pool")
    async def register_pool(request: Request) -> dict[str, str]:
        body = await request.json()
        secret_name = str(body["secret_name"])
        kid = str(body["kid"])
        pub_pem = str(body["pub_pem"]).encode("ascii")
        with lock:
            pool_secrets[secret_name] = {
                "kid": kid.encode("ascii"),
                "signing.pub": pub_pem,
            }
            if secret_name not in pool_secret_names:
                pool_secret_names.append(secret_name)
                jwks_service._secret_names = list(pool_secret_names)
            jwks_service._refreshed_at = float("-inf")
        return {"kid": kid}

    @app.post("/_test/sidecar/{scope}/{sandbox_id}")
    def provision_sidecar(scope: str, sandbox_id: str) -> dict[str, Any]:
        material = generate_sidecar_signing_material(sandbox_id, scope=scope)
        archive_bytes = build_docker_signing_key_archive(material.private_pem)
        workload = {
            "metadata": {
                "name": sandbox_id,
                "annotations": {EGRESS_SIGNING_JWK_ANNOTATION: material.jwk_json},
            },
            "spec": {
                "template": {
                    "metadata": {
                        "annotations": {EGRESS_SIGNING_JWK_ANNOTATION: material.jwk_json}
                    },
                    "spec": {
                        "containers": [
                            {
                                "name": "egress",
                                "env": [
                                    {
                                        "name": OPENSANDBOX_EGRESS_RESOLVER_SIGNING_KEY_DIR,
                                        "value": EGRESS_SIGNING_KEY_MOUNT_PATH,
                                    },
                                    {
                                        "name": OPENSANDBOX_EGRESS_RESOLVER_SIGNING_KID,
                                        "value": material.kid,
                                    },
                                ],
                            }
                        ]
                    },
                }
            },
        }
        with lock:
            sidecar_workloads[(scope, sandbox_id)] = workload
        jwks_service.invalidate_sandbox(sandbox_id)
        return {
            "kid": material.kid,
            "jwk": material.jwk,
            "private_pem": material.private_pem,
            "archive_b64": base64.b64encode(archive_bytes).decode("ascii"),
            "mount_path": EGRESS_SIGNING_KEY_MOUNT_PATH,
        }

    @app.post("/_test/sidecar/{scope}/{sandbox_id}/rotate")
    def rotate_sidecar(scope: str, sandbox_id: str) -> dict[str, Any]:
        with lock:
            workload = sidecar_workloads.get((scope, sandbox_id))
        if workload is None:
            raise HTTPException(status_code=404, detail="workload not found")
        rotated = generate_sidecar_signing_material(sandbox_id, scope=scope)
        patch_body = build_egress_signing_rotation_patch(
            workload,
            "template",
            new_kid=rotated.kid,
            new_jwk_json=rotated.jwk_json,
        )
        archive_bytes = build_docker_signing_key_archive(rotated.private_pem)
        with lock:
            workload["metadata"]["annotations"].update(patch_body["metadata"]["annotations"])
            workload["spec"]["template"]["spec"]["containers"] = patch_body["spec"]["template"][
                "spec"
            ]["containers"]
        jwks_service.invalidate_sandbox(sandbox_id)
        return {
            "kid": rotated.kid,
            "jwk": rotated.jwk,
            "private_pem": rotated.private_pem,
            "archive_b64": base64.b64encode(archive_bytes).decode("ascii"),
            "mount_path": EGRESS_SIGNING_KEY_MOUNT_PATH,
        }

    @app.delete("/_test/sidecar/{scope}/{sandbox_id}")
    def delete_sidecar(scope: str, sandbox_id: str) -> dict[str, str]:
        with lock:
            sidecar_workloads.pop((scope, sandbox_id), None)
        jwks_service.invalidate_sandbox(sandbox_id)
        return {"deleted": sandbox_id}

    return app


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--port", type=int, required=True)
    parser.add_argument("--cert", required=True)
    parser.add_argument("--key", required=True)
    parser.add_argument("--api-key", required=True)
    args = parser.parse_args()
    app = create_app(api_key=args.api_key)
    uvicorn.run(
        app,
        host="127.0.0.1",
        port=args.port,
        ssl_certfile=args.cert,
        ssl_keyfile=args.key,
        log_level="error",
        access_log=False,
    )


if __name__ == "__main__":
    main()
