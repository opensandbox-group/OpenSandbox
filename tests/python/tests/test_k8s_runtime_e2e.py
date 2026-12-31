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
"""Kubernetes Server runtime E2E coverage for egress enforcement, managed PVCs, /v1/pools, and auto-renew."""

from __future__ import annotations

import asyncio
import json
import os
import subprocess
import time
from datetime import timedelta
from uuid import uuid4

import httpx
import pytest
from opensandbox import Sandbox
from opensandbox.exceptions import SandboxApiException
from opensandbox.models.sandboxes import (
    PVC,
    NetworkPolicy,
    NetworkRule,
    RenewalPolicy,
    SandboxImageSpec,
    SandboxLifecycle,
    Volume,
)

from tests.base_e2e_test import (
    TEST_API_KEY,
    TEST_DOMAIN,
    TEST_PROTOCOL,
    create_connection_config,
    get_e2e_sandbox_resource,
    get_sandbox_image,
    is_kubernetes_runtime,
    is_secure_access_verifiable,
)

E2E_NAMESPACE = os.getenv("OPENSANDBOX_E2E_NAMESPACE", "opensandbox-e2e")
SERVER_NAMESPACE = os.getenv("SERVER_NAMESPACE", "opensandbox-system")
EXECD_POOL_IMAGE = os.getenv("EXECD_IMG", "opensandbox/execd:e2e-local")

pytestmark = [
    pytest.mark.e2e,
    pytest.mark.skipif(
        not is_kubernetes_runtime(),
        reason="Kubernetes runtime E2E tests require OPENSANDBOX_E2E_RUNTIME=kubernetes",
    ),
]


def _kubectl(*args: str, check: bool = True) -> subprocess.CompletedProcess[str]:
    proc = subprocess.run(
        ["kubectl", *args],
        capture_output=True,
        text=True,
        check=False,
        timeout=60,
    )
    if check and proc.returncode != 0:
        raise AssertionError(
            f"kubectl {' '.join(args)} failed (rc={proc.returncode}): {proc.stderr}"
        )
    return proc


async def _probe_in_cluster_http(sandbox: Sandbox, host: str, port: int = 80) -> bool:
    """Attempt an HTTP GET /health using Bash /dev/tcp so minimal images without curl work deterministically."""
    probe_cmd = (
        f"timeout 4 bash -c "
        f"'exec 3<>/dev/tcp/{host}/{port} && "
        f'printf "GET /health HTTP/1.0\\r\\nHost: {host}\\r\\n\\r\\n" >&3 && '
        f"head -n 1 <&3'"
    )
    res = await sandbox.commands.run(probe_cmd)
    stdout = "".join(m.text for m in res.logs.stdout)
    return res.error is None and "200" in stdout


@pytest.mark.asyncio
async def test_k8s_egress_sidecar_data_plane_enforcement() -> None:
    """Verify real dns+nft egress blocking, allow-rule patching, and rule deletion in a K8s Pod."""
    target_host = f"opensandbox-server.{SERVER_NAMESPACE}.svc.cluster.local"
    config = create_connection_config()
    sandbox = await Sandbox.create(
        image=SandboxImageSpec(get_sandbox_image()),
        resource=get_e2e_sandbox_resource(),
        connection_config=config,
        timeout=timedelta(minutes=5),
        ready_timeout=timedelta(seconds=90),
        network_policy=NetworkPolicy(defaultAction="deny", egress=[]),
        secure_access=is_secure_access_verifiable(),
    )
    try:
        assert not await _probe_in_cluster_http(sandbox, target_host), (
            "Default-deny egress policy must block in-cluster HTTP before allow rule is patched"
        )

        await sandbox.patch_egress_rules(
            [NetworkRule(action="allow", target=target_host)]
        )

        allowed = False
        deadline = time.monotonic() + 20.0
        while time.monotonic() < deadline:
            if await _probe_in_cluster_http(sandbox, target_host):
                allowed = True
                break
            await asyncio.sleep(1.0)
        assert allowed, f"Patched allow rule for {target_host} did not take effect"

        await sandbox.delete_egress_rules([target_host])

        blocked_again = False
        deadline = time.monotonic() + 20.0
        while time.monotonic() < deadline:
            if not await _probe_in_cluster_http(sandbox, target_host):
                blocked_again = True
                break
            await asyncio.sleep(1.0)
        assert blocked_again, f"Deleted allow rule for {target_host} still permitted traffic"
    finally:
        await sandbox.destroy()


@pytest.mark.asyncio
async def test_k8s_dynamic_managed_pvc_lifecycle_and_ownership_guard() -> None:
    """Verify createIfNotExists + deleteOnSandboxTermination auto-provisioning, cross-sandbox guard, and cleanup."""
    claim_name = f"e2e-managed-pvc-{uuid4().hex[:10]}"
    mount_path = "/mnt/managed-pvc"
    config = create_connection_config()
    owner_sandbox: Sandbox | None = None

    try:
        owner_sandbox = await Sandbox.create(
            image=SandboxImageSpec(get_sandbox_image()),
            resource=get_e2e_sandbox_resource(),
            connection_config=config,
            timeout=timedelta(minutes=5),
            ready_timeout=timedelta(seconds=120),
            volumes=[
                Volume(
                    name="managed-data",
                    pvc=PVC(
                        claimName=claim_name,
                        createIfNotExists=True,
                        deleteOnSandboxTermination=True,
                        storage="1Gi",
                        accessModes=["ReadWriteOnce"],
                    ),
                    mountPath=mount_path,
                )
            ],
            secure_access=is_secure_access_verifiable(),
        )

        pvc_json = json.loads(
            _kubectl("get", "pvc", claim_name, "-n", E2E_NAMESPACE, "-o", "json").stdout
        )
        labels = (pvc_json.get("metadata") or {}).get("labels") or {}
        assert labels.get("opensandbox.io/volume-managed-by") == "server"
        assert labels.get("opensandbox.io/id") == owner_sandbox.id

        await owner_sandbox.files.write_file(f"{mount_path}/marker.txt", "managed-pvc-ok")
        assert (
            await owner_sandbox.files.read_file(f"{mount_path}/marker.txt")
            == "managed-pvc-ok"
        )

        # Another sandbox must be blocked from mounting a managed PVC owned by a live sandbox.
        with pytest.raises(SandboxApiException) as ownership_err:
            intruder = await Sandbox.create(
                image=SandboxImageSpec(get_sandbox_image()),
                resource=get_e2e_sandbox_resource(),
                connection_config=config,
                timeout=timedelta(minutes=2),
                ready_timeout=timedelta(seconds=30),
                volumes=[
                    Volume(
                        name="intruder-vol",
                        pvc=PVC(claimName=claim_name),
                        mountPath=mount_path,
                    )
                ],
                secure_access=is_secure_access_verifiable(),
            )
            await intruder.destroy()
        assert ownership_err.value.status_code in (400, 409)

        await owner_sandbox.destroy()
        owner_sandbox = None

        deadline = time.monotonic() + 90.0
        deleted = False
        while time.monotonic() < deadline:
            probe = _kubectl(
                "get",
                "pvc",
                claim_name,
                "-n",
                E2E_NAMESPACE,
                "--ignore-not-found",
                "-o",
                "name",
            )
            if not probe.stdout.strip():
                deleted = True
                break
            await asyncio.sleep(1.5)
        assert deleted, f"Managed PVC {claim_name} was not deleted after sandbox termination"
    finally:
        if owner_sandbox is not None:
            try:
                await owner_sandbox.destroy()
            except Exception:
                pass
        _kubectl(
            "delete",
            "pvc",
            claim_name,
            "-n",
            E2E_NAMESPACE,
            "--ignore-not-found=true",
            "--wait=false",
            check=False,
        )


@pytest.mark.asyncio
async def test_k8s_server_pools_http_crud() -> None:
    """Exercise out-of-spec Kubernetes /v1/pools CRUD endpoints end-to-end."""
    pool_name = f"e2e-api-pool-{uuid4().hex[:8]}"
    headers = {"OPEN-SANDBOX-API-KEY": TEST_API_KEY} if TEST_API_KEY else {}

    create_payload = {
        "name": pool_name,
        "template": {
            "spec": {
                "terminationGracePeriodSeconds": 0,
                "containers": [
                    {
                        "name": "sandbox-container",
                        "image": EXECD_POOL_IMAGE,
                        "imagePullPolicy": "IfNotPresent",
                        "command": ["/bootstrap.sh", "sleep", "3600"],
                        "env": [
                            {"name": "EXECD_INIT", "value": "1"},
                            {"name": "EXECD", "value": "/execd"},
                        ],
                        "resources": {
                            "requests": {"cpu": "100m", "memory": "128Mi"},
                            "limits": {"cpu": "250m", "memory": "256Mi"},
                        },
                    }
                ],
            }
        },
        "capacitySpec": {
            "bufferMax": 1,
            "bufferMin": 1,
            "poolMax": 2,
            "poolMin": 0,
        },
    }

    async with httpx.AsyncClient(
        base_url=f"{TEST_PROTOCOL}://{TEST_DOMAIN}",
        headers=headers,
        timeout=30.0,
        trust_env=False,
    ) as client:
        created = False
        try:
            create_resp = await client.post("/v1/pools", json=create_payload)
            assert create_resp.status_code == 201, create_resp.text
            created = True
            assert create_resp.json()["name"] == pool_name

            dup_resp = await client.post("/v1/pools", json=create_payload)
            assert dup_resp.status_code == 409

            list_resp = await client.get("/v1/pools")
            assert list_resp.status_code == 200
            pool_names = [item["name"] for item in list_resp.json().get("items", [])]
            assert pool_name in pool_names

            get_resp = await client.get(f"/v1/pools/{pool_name}")
            assert get_resp.status_code == 200
            assert get_resp.json()["capacitySpec"]["poolMax"] == 2

            update_resp = await client.put(
                f"/v1/pools/{pool_name}",
                json={
                    "capacitySpec": {
                        "bufferMax": 1,
                        "bufferMin": 1,
                        "poolMax": 3,
                        "poolMin": 0,
                    }
                },
            )
            assert update_resp.status_code == 200, update_resp.text
            assert update_resp.json()["capacitySpec"]["poolMax"] == 3

            del_resp = await client.delete(f"/v1/pools/{pool_name}")
            assert del_resp.status_code == 204
            created = False

            deadline = time.monotonic() + 30.0
            gone = False
            while time.monotonic() < deadline:
                after = await client.get(f"/v1/pools/{pool_name}")
                if after.status_code == 404:
                    gone = True
                    break
                await asyncio.sleep(1.0)
            assert gone, f"Pool {pool_name} still existed after DELETE /v1/pools/{pool_name}"
        finally:
            if created:
                await client.delete(f"/v1/pools/{pool_name}")


@pytest.mark.asyncio
async def test_k8s_renewal_policy_extends_expiration_on_access() -> None:
    """Verify access traffic through server-proxy or ingress-gateway+Redis extends BatchSandbox expiration."""
    config = create_connection_config()
    initial_ttl = timedelta(seconds=90)
    sandbox = await Sandbox.create(
        image=SandboxImageSpec(get_sandbox_image()),
        resource=get_e2e_sandbox_resource(),
        connection_config=config,
        timeout=initial_ttl,
        ready_timeout=timedelta(seconds=90),
        lifecycle=SandboxLifecycle(renewal_policy=RenewalPolicy(extend_seconds=300)),
        secure_access=is_secure_access_verifiable(),
    )
    try:
        initial_info = await sandbox.get_info()
        assert initial_info.expires_at is not None
        baseline_ceiling = initial_info.created_at + timedelta(seconds=150)

        # Wait past renew_intent.min_interval_seconds (configured to 2s in K8s E2E)
        # in case readiness /ping already consumed the initial cooldown slot.
        await asyncio.sleep(3.0)
        run_res = await sandbox.commands.run("printf 'trigger-renew'")
        assert run_res.error is None

        deadline = time.monotonic() + 25.0
        renewed = False
        latest_expires = initial_info.expires_at
        while time.monotonic() < deadline:
            info = await sandbox.get_info()
            assert info.expires_at is not None
            latest_expires = info.expires_at
            if info.expires_at > baseline_ceiling:
                renewed = True
                break
            await asyncio.sleep(1.0)

        assert renewed, (
            f"Expected access-driven renewal to push expires_at past {baseline_ceiling}, "
            f"got {latest_expires} (created_at={initial_info.created_at})"
        )
    finally:
        await sandbox.destroy()
