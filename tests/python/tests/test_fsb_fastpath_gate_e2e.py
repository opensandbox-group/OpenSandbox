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

"""Lightweight label-free Fast-Sandbox Containerd FastPath E2E gate.

Driven by ``scripts/fast-sandbox-containerd-e2e.sh`` across three phases on
plain ``ubuntu-latest`` (no ``/dev/kvm`` required):
  - ``phase_header``: FastPath gRPC lifecycle, disconnect rollback (#3869),
    ``header`` route mode (f1/f2 signed scopes), two-hop WebSocket PTY &
    ``/metrics/watch`` SSE, egress & credential-vault FastPath relay CAS,
    multi-tenant ``/templates`` & sandbox ``404`` isolation, and ResourceAware
    ``400`` / ``429`` admission & capacity saturation.
  - ``phase_uri``: ``uri`` route mode (``/<f1...|f2...>/...``) for HTTP,
    expiring signed routes, WebSocket PTY upgrade stripping, and SSE.
  - ``phase_ha``: Multi-replica split control plane (``--role=controller`` x2
    leader election + ``--role=fastpath`` x2) concurrent leader + FastPath Pod
    kill and ``opensandbox-server`` gRPC channel recovery.
"""

from __future__ import annotations

import asyncio
import json
import logging
import os
import subprocess
import time
import uuid
from datetime import datetime, timedelta, timezone
from urllib.parse import quote, urlsplit

import httpx
import pytest
from opensandbox.config import ConnectionConfig
from opensandbox.exceptions import SandboxApiException
from opensandbox.manager import SandboxManager
from opensandbox.models.sandboxes import NetworkPolicy, NetworkRule
from opensandbox.sandbox import Sandbox

from tests.support.execd_stream_assertions import (
    assert_metrics_watch_sse_async,
    assert_pty_session_roundtrip_async,
)
from tests.support.secure_access_assertions import (
    INGRESS_ROUTE_HEADER,
    assert_secure_access_async,
    header_value,
)

logger = logging.getLogger(__name__)

FSB_GATE_ENABLED = os.getenv("OPENSANDBOX_TEST_FSB_GATE", "") == "1"
FSB_DOMAIN = os.getenv("OPENSANDBOX_TEST_DOMAIN", "127.0.0.1:18080")
FSB_PROTOCOL = os.getenv("OPENSANDBOX_TEST_PROTOCOL", "http")
TENANT_A_KEY = os.getenv(
    "OPENSANDBOX_TEST_FSB_TENANT_A_KEY", "fsb-tenant-a-secret-key"
)
TENANT_B_KEY = os.getenv(
    "OPENSANDBOX_TEST_FSB_TENANT_B_KEY", "fsb-tenant-b-secret-key"
)
TENANT_A_NS = os.getenv(
    "OPENSANDBOX_TEST_FSB_TENANT_A_NS", "opensandbox-tenant-a"
)
TENANT_B_NS = os.getenv(
    "OPENSANDBOX_TEST_FSB_TENANT_B_NS", "opensandbox-tenant-b"
)
SYSTEM_NS = os.getenv("OPENSANDBOX_TEST_FSB_SYSTEM_NS", "opensandbox-system")
KIND_NODE = os.getenv(
    "OPENSANDBOX_TEST_FSB_KIND_NODE", "fsb-containerd-e2e-control-plane"
)
WORKLOAD_IMAGE = os.getenv(
    "OPENSANDBOX_TEST_FSB_WORKLOAD_IMAGE",
    "docker.io/opensandbox/fsb-containerd-workload:e2e-local",
)
POOL_RESOURCES = {"cpu": "500m", "memory": "256Mi"}
TEMPLATE_ENTRYPOINT = ["/opt/opensandbox/bootstrap.sh", "sleep", "3600"]
LEADER_LEASE_NAME = "fast-sandbox-reconciler.sandbox.fast.io"

pytestmark = pytest.mark.skipif(
    not FSB_GATE_ENABLED,
    reason="OPENSANDBOX_TEST_FSB_GATE!=1 (requires scripts/fast-sandbox-containerd-e2e.sh)",
)


def _server_base_url() -> str:
    return f"{FSB_PROTOCOL}://{FSB_DOMAIN}"


def _auth_headers(api_key: str) -> dict[str, str]:
    return {"OPEN-SANDBOX-API-KEY": api_key}


def _connection_config(api_key: str) -> ConnectionConfig:
    return ConnectionConfig(
        domain=FSB_DOMAIN,
        protocol=FSB_PROTOCOL,
        api_key=api_key,
        request_timeout=timedelta(seconds=90),
    ).with_transport_if_missing()


def _kubectl(*args: str, check: bool = True) -> str:
    result = subprocess.run(
        ["kubectl", *args],
        capture_output=True,
        text=True,
        check=False,
    )
    if check and result.returncode != 0:
        raise RuntimeError(
            f"kubectl {' '.join(args)} failed (rc={result.returncode}): {result.stderr.strip()}"
        )
    return result.stdout.strip()


async def _wait_until(
    operation,
    timeout_sec: float,
    description: str,
    *,
    interval: float = 0.5,
):
    deadline = time.monotonic() + timeout_sec
    last = None
    while time.monotonic() < deadline:
        result = operation()
        if asyncio.iscoroutine(result):
            result = await result
        last = result
        if result:
            return result
        await asyncio.sleep(interval)
    raise AssertionError(
        f"Timed out after {timeout_sec}s waiting for {description}: last={last!r}"
    )


def _tag_workload_image_for_template(tpl_id: str) -> None:
    """Register ``tpl_id`` in Kind's ``k8s.io`` containerd namespace.

    ``FastSandboxTemplateService.resolve_template_for_create`` resolves
    ``format="native"`` templates to ``image_ref = record.template_id``; tagging
    the preloaded containerd workload image under ``tpl_id`` lets ``fastlet``'s
    containerd driver resolve it locally in 0ms without a Firecracker/KVM build.
    """
    result = subprocess.run(
        [
            "docker",
            "exec",
            KIND_NODE,
            "ctr",
            "-n",
            "k8s.io",
            "images",
            "tag",
            "--force",
            WORKLOAD_IMAGE,
            tpl_id,
        ],
        capture_output=True,
        text=True,
        check=False,
    )
    if result.returncode != 0:
        raise RuntimeError(
            f"ctr images tag {WORKLOAD_IMAGE} -> {tpl_id} failed "
            f"(rc={result.returncode}): {result.stderr.strip()}"
        )


def _untag_template_image_best_effort(tpl_id: str | None) -> None:
    if not tpl_id:
        return
    subprocess.run(
        ["docker", "exec", KIND_NODE, "ctr", "-n", "k8s.io", "images", "rm", tpl_id],
        capture_output=True,
        text=True,
        check=False,
    )


def _patch_template_terminal_status(
    tenant_ns: str,
    tpl_id: str,
    *,
    phase: str,
    reason: str,
    message: str,
) -> None:
    """Mark a ``SandboxTemplate`` CR terminal at its current ``metadata.generation``.

    ``SandboxTemplateReconciler`` treats a template as terminal only when
    ``status.observedGeneration == metadata.generation`` and ``status.phase`` is
    ``Succeeded`` or ``Failed`` (with a non-retryable ``BuildSucceeded`` reason).
    """
    gen_str = _kubectl(
        "-n",
        tenant_ns,
        "get",
        "sandboxtemplate",
        tpl_id,
        "-o",
        "jsonpath={.metadata.generation}",
    )
    gen = int(gen_str or "1")
    cond_status = "True" if phase == "Succeeded" else "False"
    _kubectl(
        "-n",
        tenant_ns,
        "patch",
        "sandboxtemplate",
        tpl_id,
        "--subresource=status",
        "--type=merge",
        "-p",
        json.dumps(
            {
                "status": {
                    "observedGeneration": gen,
                    "phase": phase,
                    "conditions": [
                        {
                            "type": "BuildSucceeded",
                            "status": cond_status,
                            "reason": reason,
                            "message": message,
                            "lastTransitionTime": "2026-01-01T00:00:00Z",
                        }
                    ],
                }
            }
        ),
    )
    # Remove any unscheduled KVM builder pod spawned before the synthetic status patch.
    _kubectl(
        "-n",
        tenant_ns,
        "delete",
        "pod",
        "-l",
        f"sandbox.fast.io/sandboxtemplate={tpl_id}",
        "--ignore-not-found=true",
        check=False,
    )


async def _create_ready_containerd_template(
    api_key: str,
    tenant_ns: str,
    *,
    cpu: str = "500m",
    memory: str = "256Mi",
    register_image: bool = True,
) -> str:
    async with httpx.AsyncClient(
        base_url=_server_base_url(),
        headers=_auth_headers(api_key),
        timeout=30.0,
        trust_env=False,
    ) as http:
        created = await http.post(
            "/v1/templates",
            json={
                "image": WORKLOAD_IMAGE,
                "format": "native",
                "publish": "s3://sandbox-images/publish",
                "entrypoint": TEMPLATE_ENTRYPOINT,
                "resourceLimits": {
                    "cpu": cpu,
                    "memory": memory,
                    "disk": "2Gi",
                },
            },
        )
        assert created.status_code == 201, created.text
        tpl_id = created.json()["templateId"]

        if register_image:
            _tag_workload_image_for_template(tpl_id)

        async def _converged() -> bool:
            cr_phase = _kubectl(
                "-n",
                tenant_ns,
                "get",
                "sandboxtemplate",
                tpl_id,
                "-o",
                "jsonpath={.status.phase}",
                check=False,
            )
            if cr_phase != "Succeeded":
                _patch_template_terminal_status(
                    tenant_ns,
                    tpl_id,
                    phase="Succeeded",
                    reason="BuildSucceeded",
                    message="Containerd workload image preloaded",
                )
            resp = await http.get(f"/v1/templates/{tpl_id}")
            return (
                resp.status_code == 200
                and resp.json()["status"]["phase"] == "Succeeded"
            )

        await _wait_until(
            _converged, 25.0, f"template {tpl_id} watch-converged to Succeeded"
        )
        return tpl_id


async def _delete_template_best_effort(
    api_key: str, tpl_id: str | None
) -> None:
    if not tpl_id:
        return
    try:
        async with httpx.AsyncClient(
            base_url=_server_base_url(),
            headers=_auth_headers(api_key),
            timeout=15.0,
            trust_env=False,
        ) as cleanup_http:
            await cleanup_http.delete(f"/v1/templates/{tpl_id}")
    except Exception as exc:  # noqa: BLE001 - cleanup must not mask test failure
        logger.warning("cleanup template %s failed: %s", tpl_id, exc)
    finally:
        _untag_template_image_best_effort(tpl_id)


async def _kill_and_wait_gone(
    manager: SandboxManager, sandbox_id: str | None
) -> None:
    if not sandbox_id:
        return
    try:
        await manager.kill_sandbox(sandbox_id)
    except Exception as exc:  # noqa: BLE001 - cleanup must not mask test failure
        logger.warning("cleanup kill %s failed: %s", sandbox_id, exc)

    async def _gone() -> bool:
        try:
            await manager.get_sandbox_info(sandbox_id)
            return False
        except SandboxApiException as exc:
            return exc.status_code == 404

    await _wait_until(_gone, 60.0, f"sandbox {sandbox_id} deleted")


@pytest.mark.asyncio
class TestFsbFastPathGateHeaderPhase:
    """Phase 1: header route mode on default chart topology."""

    async def test_phase_header_01_lifecycle_egress_vault_cas_and_streams(
        self,
    ) -> None:
        cfg_a = _connection_config(TENANT_A_KEY)
        manager_a = await SandboxManager.create(cfg_a)
        sandbox: Sandbox | None = None
        tpl_a: str | None = None
        try:
            tpl_a = await _create_ready_containerd_template(
                TENANT_A_KEY, TENANT_A_NS
            )
            sandbox = await Sandbox.create_from_template(
                tpl_a,
                timeout=timedelta(minutes=15),
                ready_timeout=timedelta(seconds=90),
                secure_access=True,
                connection_config=cfg_a,
                metadata={"suite": "fastpath-gate", "tier": "header"},
                network_policy=NetworkPolicy(
                    defaultAction="deny",
                    egress=[NetworkRule(action="allow", target="example.com")],
                ),
            )
            assert sandbox.id.startswith("fsb-")

            async def _running_info():
                try:
                    current = await manager_a.get_sandbox_info(sandbox.id)
                except SandboxApiException as exc:
                    if exc.status_code == 404:
                        return None
                    raise
                return current if current.status.state == "Running" else None

            info = await _wait_until(
                _running_info, 30.0, f"sandbox {sandbox.id} Running in informer"
            )
            assert info.id == sandbox.id
            assert info.status.state == "Running"
            assert info.metadata.get("suite") == "fastpath-gate"

            # Header route mode: OpenSandbox-Ingress-To carries f1.* scope;
            # signed endpoint carries f2.* expiring scope + expiry enforcement.
            execd_ep = await sandbox.get_endpoint(44772)
            route_hdr = header_value(execd_ep.headers, INGRESS_ROUTE_HEADER)
            assert route_hdr is not None and route_hdr.startswith("f1.")
            await assert_secure_access_async(
                sandbox,
                protocol=FSB_PROTOCOL,
                expect_execd_token=False,
                expected_signed_prefix="f2.",
            )

            # Data-plane commands, files, two-hop WebSocket PTY, and /metrics/watch SSE.
            cmd_res = await sandbox.commands.run("echo fastpath-header-ok")
            assert cmd_res.error is None
            assert "fastpath-header-ok" in cmd_res.logs.stdout[0].text

            await sandbox.files.write_file("/tmp/fsb-gate.txt", "containerd-ok")
            assert (
                await sandbox.files.read_file("/tmp/fsb-gate.txt")
                == "containerd-ok"
            )

            req_headers = execd_ep.build_request_headers(cfg_a)
            await assert_pty_session_roundtrip_async(
                execd_ep,
                req_headers,
                marker="fsb-header-pty-ok",
                protocol=FSB_PROTOCOL,
            )
            await assert_metrics_watch_sse_async(
                execd_ep,
                req_headers,
                protocol=FSB_PROTOCOL,
                min_samples=2,
            )

            # JSON Merge Patch metadata + renew expiration.
            async with httpx.AsyncClient(
                base_url=_server_base_url(),
                headers=_auth_headers(TENANT_A_KEY),
                timeout=30.0,
                trust_env=False,
            ) as http:
                patch_up = await http.patch(
                    f"/v1/sandboxes/{sandbox.id}/metadata",
                    json={"stage": "patched", "tier": None},
                )
                assert patch_up.status_code == 200, patch_up.text
                refreshed = await manager_a.get_sandbox_info(sandbox.id)
                assert refreshed.metadata.get("stage") == "patched"
                assert "tier" not in refreshed.metadata

                # Reserved prefix rejection (400)
                bad_meta = await http.patch(
                    f"/v1/sandboxes/{sandbox.id}/metadata",
                    json={"opensandbox.io/reserved": "nope"},
                )
                assert bad_meta.status_code == 400

                # Renew expiration via FastPath UpdateExpiration CAS
                new_expiry = (
                    datetime.now(timezone.utc) + timedelta(minutes=25)
                ).isoformat()
                renew_resp = await http.post(
                    f"/v1/sandboxes/{sandbox.id}/renew-expiration",
                    json={"expiresAt": new_expiry},
                )
                assert renew_resp.status_code == 200, renew_resp.text

                # FastPath Handler Relay -> real opensandbox/egress (fast-sandbox profile):
                # NetworkPolicy GET / PATCH / DELETE + Credential Vault CRUD & 412 CAS conflict.
                np_get = await http.get(
                    f"/v1/sandboxes/{sandbox.id}/networkpolicy"
                )
                assert np_get.status_code == 200, np_get.text
                assert np_get.json()["policy"]["defaultAction"] == "deny"

                np_patch = await http.patch(
                    f"/v1/sandboxes/{sandbox.id}/networkpolicy",
                    json=[{"action": "allow", "target": "github.com"}],
                )
                assert np_patch.status_code == 200, np_patch.text

                np_del = await http.request(
                    "DELETE",
                    f"/v1/sandboxes/{sandbox.id}/networkpolicy",
                    json=["example.com"],
                )
                assert np_del.status_code == 200, np_del.text

                vault_base = f"/v1/sandboxes/{sandbox.id}/credential-vault"
                cred_name = "team:api.token_v1"
                bind_name = "team:bind.api_v1"
                secret_val = "fsb-super-secret-token"

                # Disallowed host (example.com was deleted above) must fail closed with 400.
                v_disallowed = await http.post(
                    vault_base,
                    json={
                        "credentials": [
                            {
                                "name": cred_name,
                                "source": {"type": "inline", "value": secret_val},
                            }
                        ],
                        "bindings": [
                            {
                                "name": bind_name,
                                "match": {
                                    "schemes": ["https"],
                                    "hosts": ["api.example.com"],
                                    "methods": ["GET"],
                                    "paths": ["/v1/*"],
                                },
                                "auth": {
                                    "type": "bearer",
                                    "credential": cred_name,
                                },
                            }
                        ],
                    },
                )
                assert v_disallowed.status_code == 400, v_disallowed.text
                assert "not allowed by egress policy" in v_disallowed.text

                # Allowed host (github.com added via PATCH /networkpolicy above) succeeds with 201.
                v_create = await http.post(
                    vault_base,
                    json={
                        "credentials": [
                            {
                                "name": cred_name,
                                "source": {"type": "inline", "value": secret_val},
                            }
                        ],
                        "bindings": [
                            {
                                "name": bind_name,
                                "match": {
                                    "schemes": ["https"],
                                    "hosts": ["github.com"],
                                    "methods": ["GET"],
                                    "paths": ["/v1/*"],
                                },
                                "auth": {
                                    "type": "bearer",
                                    "credential": cred_name,
                                },
                            }
                        ],
                    },
                )
                assert v_create.status_code == 201, v_create.text
                assert secret_val not in v_create.text
                rev1 = v_create.json()["revision"]

                v_patch = await http.patch(
                    vault_base,
                    json={
                        "expectedRevision": rev1,
                        "credentials": {
                            "add": [
                                {
                                    "name": "extra-cred",
                                    "source": {
                                        "type": "inline",
                                        "value": "extra-secret",
                                    },
                                }
                            ]
                        },
                    },
                )
                assert v_patch.status_code == 200, v_patch.text
                rev2 = v_patch.json()["revision"]
                assert rev2 > rev1

                # Stale expectedRevision over FastPath relay must map to 412 Precondition Failed.
                v_stale = await http.patch(
                    vault_base,
                    json={
                        "expectedRevision": rev1,
                        "credentials": {"delete": ["extra-cred"]},
                    },
                )
                assert v_stale.status_code == 412, v_stale.text

                v_cred = await http.get(
                    f"{vault_base}/credentials/{quote(cred_name, safe='')}"
                )
                assert v_cred.status_code == 200, v_cred.text
                v_bind = await http.get(
                    f"{vault_base}/bindings/{quote(bind_name, safe='')}"
                )
                assert v_bind.status_code == 200, v_bind.text

                v_del = await http.delete(vault_base)
                assert v_del.status_code in (200, 204), v_del.text
                v_after = await http.get(vault_base)
                assert v_after.status_code == 404

                # Diagnostics surface on FastPath backend
                diag_ctx = await http.get(
                    f"/v1/sandboxes/{sandbox.id}/diagnostics/context"
                )
                assert diag_ctx.status_code == 200, diag_ctx.text
                assert diag_ctx.json()["sandboxId"] == sandbox.id
                diag_ev = await http.get(
                    f"/v1/sandboxes/{sandbox.id}/diagnostics/events?scope=runtime"
                )
                assert diag_ev.status_code == 200, diag_ev.text
                diag_logs = await http.get(
                    f"/v1/sandboxes/{sandbox.id}/diagnostics/logs?scope=container"
                )
                assert diag_logs.status_code == 501, diag_logs.text

                # Containerd runtime rejects checkpoint pause with SnapshotUnsupported
                # and rolls back spec.state to Running without disrupting the live container.
                pause_resp = await http.post(
                    f"/v1/sandboxes/{sandbox.id}/pause"
                )
                assert pause_resp.status_code in (400, 409, 500, 501), (
                    pause_resp.text
                )
                assert "SnapshotUnsupported" in pause_resp.text

            post_pause_cmd = await sandbox.commands.run(
                "echo still-running-after-pause-rollback"
            )
            assert post_pause_cmd.error is None
            assert (
                "still-running-after-pause-rollback"
                in post_pause_cmd.logs.stdout[0].text
            )
        finally:
            await _kill_and_wait_gone(
                manager_a, sandbox.id if sandbox else None
            )
            await _delete_template_best_effort(TENANT_A_KEY, tpl_a)
            await manager_a.close()
            await cfg_a.close_transport_if_owned()

    async def test_phase_header_02_aborted_create_disconnect_rolls_back_sandbox_cr(
        self,
    ) -> None:
        parsed = urlsplit(_server_base_url())
        host = parsed.hostname or "127.0.0.1"
        port = parsed.port or 80
        probe_tag = f"abort-{uuid.uuid4().hex[:10]}"
        tpl_a: str | None = None
        fastlet_pod: str | None = None
        hold_installed = False

        def _release_egress_hold() -> None:
            nonlocal hold_installed
            if not hold_installed or not fastlet_pod:
                return
            _kubectl(
                "-n",
                TENANT_A_NS,
                "exec",
                fastlet_pod,
                "-c",
                "egress",
                "--",
                "nft",
                "delete",
                "table",
                "inet",
                "test_hold_create",
                check=False,
            )
            hold_installed = False

        def _find_inflight_sandbox_id() -> str | None:
            raw = _kubectl(
                "-n",
                TENANT_A_NS,
                "get",
                "sandboxes",
                "-o",
                "json",
                check=False,
            )
            if not raw:
                return None
            payload = json.loads(raw)
            for item in payload.get("items", []):
                meta = item.get("metadata") or {}
                labels = meta.get("labels") or {}
                annotations = meta.get("annotations") or {}
                if any(v == probe_tag for v in labels.values()) or any(
                    probe_tag in str(v) for v in annotations.values()
                ):
                    return meta.get("name")
            return None

        try:
            tpl_a = await _create_ready_containerd_template(
                TENANT_A_KEY, TENANT_A_NS
            )
            fastlet_pods = _kubectl(
                "-n",
                TENANT_A_NS,
                "get",
                "pods",
                "-l",
                "app=sandbox-fastlet",
                "--field-selector=status.phase=Running",
                "-o",
                "jsonpath={.items[*].metadata.name}",
            ).split()
            assert fastlet_pods, f"No Running fastlet pod in {TENANT_A_NS}"
            fastlet_pod = fastlet_pods[0]

            # Hold CreateSandbox at a deterministic post-admission checkpoint:
            # FastPath persists the Sandbox CR in Kubernetes first, then fastlet
            # starts the container and invokes the local egress action handler
            # on TCP 18080 (defaultTimeout=5s). Dropping TCP 18080 in an
            # isolated nftables table parks the create RPC in-flight until we
            # confirm the CR exists and close the client socket.
            _kubectl(
                "-n",
                TENANT_A_NS,
                "exec",
                fastlet_pod,
                "-c",
                "egress",
                "--",
                "sh",
                "-ec",
                "nft delete table inet test_hold_create >/dev/null 2>&1 || true; "
                "nft add table inet test_hold_create; "
                "nft 'add chain inet test_hold_create input { type filter hook input priority -10; policy accept; tcp dport 18080 drop; }'",
            )
            hold_installed = True

            body = json.dumps(
                {
                    "templateId": tpl_a,
                    "timeout": 600,
                    "metadata": {"abort-probe": probe_tag},
                    "networkPolicy": {
                        "defaultAction": "deny",
                        "egress": [],
                    },
                }
            ).encode()

            reader, writer = await asyncio.open_connection(host, port)
            try:
                req = (
                    "POST /v1/sandboxes HTTP/1.1\r\n"
                    f"Host: {parsed.netloc}\r\n"
                    f"OPEN-SANDBOX-API-KEY: {TENANT_A_KEY}\r\n"
                    "Content-Type: application/json\r\n"
                    f"Content-Length: {len(body)}\r\n"
                    "Connection: close\r\n\r\n"
                ).encode() + body
                writer.write(req)
                await writer.drain()

                # Wait until FastPath has admitted the create and persisted the Sandbox CR.
                observed_sandbox_id = await _wait_until(
                    _find_inflight_sandbox_id,
                    15.0,
                    f"in-flight Sandbox CR persisted for abort-probe={probe_tag}",
                    interval=0.1,
                )
                assert observed_sandbox_id.startswith("fsb-")

                # Confirm the HTTP response has NOT been written yet (create is still in-flight).
                with pytest.raises(asyncio.TimeoutError):
                    await asyncio.wait_for(reader.read(1), timeout=0.05)
            finally:
                writer.close()
                try:
                    await writer.wait_closed()
                except Exception:
                    pass

            # Let uvicorn deliver http.disconnect and cancel work_task while the RPC is still parked,
            # then immediately release the egress checkpoint so rollback DeleteSandbox completes cleanly.
            await asyncio.sleep(0.15)
            _release_egress_hold()

            async with httpx.AsyncClient(
                base_url=_server_base_url(),
                headers=_auth_headers(TENANT_A_KEY),
                timeout=20.0,
                trust_env=False,
            ) as http:
                health = await http.get("/health")
                assert health.status_code == 200

                leaked: list[str] = []
                consecutive_empty = 0
                deadline = time.monotonic() + 30.0
                while time.monotonic() < deadline:
                    listed = await http.get(
                        "/v1/sandboxes",
                        params={"metadata": f"abort-probe={probe_tag}"},
                    )
                    assert listed.status_code == 200, listed.text
                    api_ids = [
                        item["id"] for item in listed.json().get("items", [])
                    ]
                    cr_id = _find_inflight_sandbox_id()
                    leaked = list(
                        dict.fromkeys(api_ids + ([cr_id] if cr_id else []))
                    )
                    if not leaked:
                        consecutive_empty += 1
                        if consecutive_empty >= 3:
                            break
                    else:
                        consecutive_empty = 0
                    await asyncio.sleep(0.5)

                for sbx_id in leaked:
                    await http.delete(f"/v1/sandboxes/{sbx_id}")
                assert not leaked, (
                    f"Disconnected FastPath create failed to roll back {observed_sandbox_id}: leaked={leaked}"
                )
        finally:
            _release_egress_hold()
            await _delete_template_best_effort(TENANT_A_KEY, tpl_a)

    async def test_phase_header_03_multi_tenant_template_and_sandbox_404_isolation(
        self,
    ) -> None:
        cfg_a = _connection_config(TENANT_A_KEY)
        cfg_b = _connection_config(TENANT_B_KEY)
        mgr_a = await SandboxManager.create(cfg_a)
        mgr_b = await SandboxManager.create(cfg_b)
        sbx_a: Sandbox | None = None
        sbx_b: Sandbox | None = None
        ready_tpl_a: str | None = None
        ready_tpl_b: str | None = None
        tpl_a_id: str | None = None

        try:
            ready_tpl_a = await _create_ready_containerd_template(
                TENANT_A_KEY, TENANT_A_NS
            )
            ready_tpl_b = await _create_ready_containerd_template(
                TENANT_B_KEY, TENANT_B_NS
            )
            sbx_a = await Sandbox.create_from_template(
                ready_tpl_a,
                timeout=timedelta(minutes=10),
                ready_timeout=timedelta(seconds=90),
                secure_access=True,
                connection_config=cfg_a,
                metadata={"tenant": "a"},
            )
            sbx_b = await Sandbox.create_from_template(
                ready_tpl_b,
                timeout=timedelta(minutes=10),
                ready_timeout=timedelta(seconds=90),
                secure_access=True,
                connection_config=cfg_b,
                metadata={"tenant": "b"},
            )
            assert sbx_a.id.startswith("fsb-")
            assert sbx_b.id.startswith("fsb-")

            async with httpx.AsyncClient(
                base_url=_server_base_url(), timeout=30.0, trust_env=False
            ) as http:
                # Unauthenticated / wrong key -> 401
                unauth = await http.get("/v1/templates")
                assert unauth.status_code == 401

                # Template validation errors -> 400
                bad_res_key = await http.post(
                    "/v1/templates",
                    headers=_auth_headers(TENANT_A_KEY),
                    json={
                        "image": "alpine:3.20",
                        "format": "native",
                        "publish": "s3://sandbox-images/publish",
                        "resourceLimits": {"ephemeral-storage": "2Gi"},
                    },
                )
                assert bad_res_key.status_code == 400

                bad_oci_tag = await http.post(
                    "/v1/templates",
                    headers=_auth_headers(TENANT_A_KEY),
                    json={
                        "image": "alpine:3.20",
                        "format": "overlaybd",
                        "publish": "oci://registry.local:5000/templates/demo:latest",
                    },
                )
                assert bad_oci_tag.status_code == 400

                # Tenant A creates a template in opensandbox-tenant-a
                created_tpl = await http.post(
                    "/v1/templates",
                    headers=_auth_headers(TENANT_A_KEY),
                    json={
                        "image": "alpine:3.20",
                        "format": "native",
                        "publish": "s3://sandbox-images/publish",
                        "metadata": {"owner": "tenant-a"},
                    },
                )
                assert created_tpl.status_code == 201, created_tpl.text
                tpl_a_id = created_tpl.json()["templateId"]

                # Tenant A sees its template; Tenant B must never see or probe it (404).
                list_a = await http.get(
                    "/v1/templates", headers=_auth_headers(TENANT_A_KEY)
                )
                assert list_a.status_code == 200
                assert any(
                    item["templateId"] == tpl_a_id
                    for item in list_a.json()["items"]
                )

                list_b = await http.get(
                    "/v1/templates", headers=_auth_headers(TENANT_B_KEY)
                )
                assert list_b.status_code == 200
                assert all(
                    item["templateId"] != tpl_a_id
                    for item in list_b.json()["items"]
                )

                for method, path, payload in [
                    ("GET", f"/v1/templates/{tpl_a_id}", None),
                    ("DELETE", f"/v1/templates/{tpl_a_id}", None),
                    (
                        "POST",
                        "/v1/sandboxes",
                        {"templateId": tpl_a_id, "timeout": 300},
                    ),
                    (
                        "POST",
                        "/v1/sandboxes",
                        {"templateId": ready_tpl_a, "timeout": 300},
                    ),
                    ("GET", f"/v1/sandboxes/{sbx_a.id}", None),
                    ("DELETE", f"/v1/sandboxes/{sbx_a.id}", None),
                    (
                        "GET",
                        f"/v1/sandboxes/{sbx_a.id}/endpoints/44772",
                        None,
                    ),
                ]:
                    cross = await http.request(
                        method,
                        path,
                        headers=_auth_headers(TENANT_B_KEY),
                        json=payload,
                    )
                    assert cross.status_code == 404, (
                        f"Cross-tenant {method} {path} returned {cross.status_code}: {cross.text}"
                    )

                # Non-Succeeded template create by owner also fails closed with 404.
                unready_create = await http.post(
                    "/v1/sandboxes",
                    headers=_auth_headers(TENANT_A_KEY),
                    json={"templateId": tpl_a_id, "timeout": 300},
                )
                assert unready_create.status_code == 404

                # Simulate SandboxTemplate CR build failure and assert watch convergence + message propagation.
                async def _template_failed():
                    cr_phase = _kubectl(
                        "-n",
                        TENANT_A_NS,
                        "get",
                        "sandboxtemplate",
                        tpl_a_id,
                        "-o",
                        "jsonpath={.status.phase}",
                        check=False,
                    )
                    if cr_phase != "Failed":
                        _patch_template_terminal_status(
                            TENANT_A_NS,
                            tpl_a_id,
                            phase="Failed",
                            reason="BuilderUnavailable",
                            message="KVM device unavailable on containerd node",
                        )
                    resp = await http.get(
                        f"/v1/templates/{tpl_a_id}",
                        headers=_auth_headers(TENANT_A_KEY),
                    )
                    assert resp.status_code == 200
                    data = resp.json()
                    if data["status"]["phase"] == "Failed":
                        return data
                    return None

                failed_tpl = await _wait_until(
                    _template_failed, 25.0, f"template {tpl_a_id} Failed status"
                )
                assert "KVM device unavailable" in (
                    failed_tpl["status"].get("message") or ""
                )
        finally:
            await _delete_template_best_effort(TENANT_A_KEY, tpl_a_id)
            await _kill_and_wait_gone(mgr_a, sbx_a.id if sbx_a else None)
            await _kill_and_wait_gone(mgr_b, sbx_b.id if sbx_b else None)
            await _delete_template_best_effort(TENANT_A_KEY, ready_tpl_a)
            await _delete_template_best_effort(TENANT_B_KEY, ready_tpl_b)
            await mgr_a.close()
            await mgr_b.close()
            await cfg_a.close_transport_if_owned()
            await cfg_b.close_transport_if_owned()

    async def test_phase_header_04_resource_quota_400_and_pool_saturation_429(
        self,
    ) -> None:
        cfg_b = _connection_config(TENANT_B_KEY)
        mgr_b = await SandboxManager.create(cfg_b)
        active_sandboxes: list[Sandbox] = []
        ready_tpl_b: str | None = None
        oversized_tpl_id: str | None = None

        try:
            ready_tpl_b = await _create_ready_containerd_template(
                TENANT_B_KEY, TENANT_B_NS
            )
            oversized_tpl_id = await _create_ready_containerd_template(
                TENANT_B_KEY,
                TENANT_B_NS,
                cpu="8",
                memory="1Gi",
                register_image=False,
            )

            async with httpx.AsyncClient(
                base_url=_server_base_url(),
                headers=_auth_headers(TENANT_B_KEY),
                timeout=30.0,
                trust_env=False,
            ) as http:
                # 1) FastSandboxService template-mode admission guards -> 400
                env_without_init = await http.post(
                    "/v1/sandboxes",
                    json={
                        "templateId": ready_tpl_b,
                        "env": {"FOO": "bar"},
                        "timeout": 300,
                    },
                )
                assert env_without_init.status_code == 400, (
                    env_without_init.text
                )

                init_without_handler = await http.post(
                    "/v1/sandboxes",
                    json={
                        "templateId": ready_tpl_b,
                        "extensions": {
                            "bootstrap.execd.runtime-init": "enable"
                        },
                        "timeout": 300,
                    },
                )
                assert init_without_handler.status_code == 400, (
                    init_without_handler.text
                )

                # 2) ResourceAware oversized template (8 CPU > 500m*2 fastlet budget) -> FastPath InvalidArgument -> 400
                oversized_create = await http.post(
                    "/v1/sandboxes",
                    json={"templateId": oversized_tpl_id, "timeout": 300},
                )
                assert oversized_create.status_code == 400, (
                    oversized_create.text
                )

                # 3) Pool capacity saturation (maxSandboxesPerPod=2, poolMax=1) -> 3rd create returns 429
                for idx in range(2):
                    sbx = await Sandbox.create_from_template(
                        ready_tpl_b,
                        timeout=timedelta(minutes=10),
                        ready_timeout=timedelta(seconds=90),
                        secure_access=True,
                        connection_config=cfg_b,
                        metadata={"slot": str(idx)},
                    )
                    assert sbx.id.startswith("fsb-")
                    active_sandboxes.append(sbx)

                saturated = await http.post(
                    "/v1/sandboxes",
                    json={
                        "templateId": ready_tpl_b,
                        "timeout": 300,
                    },
                )
                assert saturated.status_code == 429, (
                    f"Expected 429 on saturated pool, got {saturated.status_code}: {saturated.text}"
                )

                # Free 1 slot and confirm capacity recovers cleanly.
                freed = active_sandboxes.pop()
                await _kill_and_wait_gone(mgr_b, freed.id)

                recovered: Sandbox | None = None
                recover_deadline = time.monotonic() + 30.0
                last_recover_exc: Exception | None = None
                while time.monotonic() < recover_deadline:
                    try:
                        recovered = await Sandbox.create_from_template(
                            ready_tpl_b,
                            timeout=timedelta(minutes=10),
                            ready_timeout=timedelta(seconds=90),
                            secure_access=True,
                            connection_config=cfg_b,
                            metadata={"slot": "recovered"},
                        )
                        break
                    except SandboxApiException as exc:
                        if exc.status_code != 429:
                            raise
                        last_recover_exc = exc
                        await asyncio.sleep(0.5)
                assert recovered is not None, (
                    f"Pool capacity did not recover after slot release: {last_recover_exc}"
                )
                active_sandboxes.append(recovered)
                res = await recovered.commands.run("echo capacity-recovered")
                assert res.error is None
                assert "capacity-recovered" in res.logs.stdout[0].text
        finally:
            for sbx in active_sandboxes:
                await _kill_and_wait_gone(mgr_b, sbx.id)
            await _delete_template_best_effort(TENANT_B_KEY, oversized_tpl_id)
            await _delete_template_best_effort(TENANT_B_KEY, ready_tpl_b)
            await mgr_b.close()
            await cfg_b.close_transport_if_owned()


@pytest.mark.asyncio
class TestFsbFastPathGateUriPhase:
    """Phase 2: uri route mode (/<f1...|f2...>/...) for HTTP, signed routes, WebSocket PTY, and SSE."""

    async def test_phase_uri_01_f1_f2_path_scopes_pty_websocket_and_metrics_sse(
        self,
    ) -> None:
        cfg_a = _connection_config(TENANT_A_KEY)
        mgr_a = await SandboxManager.create(cfg_a)
        sandbox: Sandbox | None = None
        tpl_a: str | None = None
        try:
            tpl_a = await _create_ready_containerd_template(
                TENANT_A_KEY, TENANT_A_NS
            )
            sandbox = await Sandbox.create_from_template(
                tpl_a,
                timeout=timedelta(minutes=10),
                ready_timeout=timedelta(seconds=90),
                secure_access=True,
                connection_config=cfg_a,
                metadata={"suite": "fastpath-gate", "tier": "uri"},
            )
            assert sandbox.id.startswith("fsb-")

            execd_ep = await sandbox.get_endpoint(44772)
            assert header_value(execd_ep.headers, INGRESS_ROUTE_HEADER) is None
            assert "/f1." in execd_ep.endpoint, (
                f"Expected URI-prefixed f1.* route scope, got {execd_ep.endpoint!r}"
            )
            signed_ep = await sandbox.get_signed_endpoint(
                44772, int(time.time()) + 300
            )
            assert "/f2." in signed_ep.endpoint, (
                f"Expected URI-prefixed f2.* route scope, got {signed_ep.endpoint!r}"
            )

            await assert_secure_access_async(
                sandbox,
                protocol=FSB_PROTOCOL,
                expect_execd_token=False,
                expected_signed_prefix="f2.",
            )

            cmd_res = await sandbox.commands.run("echo fastpath-uri-ok")
            assert cmd_res.error is None
            assert "fastpath-uri-ok" in cmd_res.logs.stdout[0].text

            await sandbox.files.write_file("/tmp/uri-mode.txt", "uri-ok")
            assert (
                await sandbox.files.read_file("/tmp/uri-mode.txt") == "uri-ok"
            )

            req_headers = execd_ep.build_request_headers(cfg_a)
            await assert_pty_session_roundtrip_async(
                execd_ep,
                req_headers,
                marker="fsb-uri-pty-ok",
                protocol=FSB_PROTOCOL,
            )
            await assert_metrics_watch_sse_async(
                execd_ep,
                req_headers,
                protocol=FSB_PROTOCOL,
                min_samples=2,
            )
        finally:
            await _kill_and_wait_gone(mgr_a, sandbox.id if sandbox else None)
            await _delete_template_best_effort(TENANT_A_KEY, tpl_a)
            await mgr_a.close()
            await cfg_a.close_transport_if_owned()


@pytest.mark.asyncio
class TestFsbFastPathGateHaPhase:
    """Phase 3: split multi-replica HA control plane leader & FastPath failover."""

    async def test_phase_ha_01_controller_leader_and_fastpath_pod_failover_recovery(
        self,
    ) -> None:
        cfg_a = _connection_config(TENANT_A_KEY)
        mgr_a = await SandboxManager.create(cfg_a)
        sbx_before: Sandbox | None = None
        sbx_after: Sandbox | None = None
        tpl_a: str | None = None

        try:
            tpl_a = await _create_ready_containerd_template(
                TENANT_A_KEY, TENANT_A_NS
            )
            # 1) Create baseline sandbox on the split HA topology (2x controller + 2x fastpath),
            #    tolerating initial 3s Fastlet heartbeat registry warmup on fresh FastPath replicas.
            warmup_deadline = time.monotonic() + 30.0
            last_warmup_exc: Exception | None = None
            while time.monotonic() < warmup_deadline:
                try:
                    sbx_before = await Sandbox.create_from_template(
                        tpl_a,
                        timeout=timedelta(minutes=15),
                        ready_timeout=timedelta(seconds=90),
                        secure_access=True,
                        connection_config=cfg_a,
                        metadata={"ha": "before-failover"},
                    )
                    break
                except SandboxApiException as exc:
                    assert exc.status_code in (429, 503), (
                        f"Unexpected pre-failover create status {exc.status_code}: {exc}"
                    )
                    last_warmup_exc = exc
                    await asyncio.sleep(1.0)
            assert sbx_before is not None, (
                f"Split HA FastPath warmup create did not converge: {last_warmup_exc}"
            )
            assert sbx_before.id.startswith("fsb-")
            res_before = await sbx_before.commands.run("echo ha-before-ok")
            assert res_before.error is None
            assert "ha-before-ok" in res_before.logs.stdout[0].text
            # Also exercise opensandbox-server's sync FastPath gRPC channel
            # (GetSandbox + UpdateExpiration) while only this single FastPath
            # replica exists, pinning BOTH async (grpc.aio) and sync channels
            # plus ingress-gateway's FastPath channel onto victim_fastpath_pod.
            await sbx_before.renew(timedelta(minutes=16))

            # 2) Identify current active Controller leader and the sole pinned FastPath replica,
            # then scale FastPath to 2 replicas so a standby peer is ready before killing the pinned peer.
            holder_before = _kubectl(
                "-n",
                SYSTEM_NS,
                "get",
                "lease",
                LEADER_LEASE_NAME,
                "-o",
                "jsonpath={.spec.holderIdentity}",
            )
            assert holder_before, "Controller Lease holderIdentity is empty"
            leader_pod = holder_before.split("_", 1)[0]
            assert leader_pod.startswith("fast-sandbox-controller-")

            initial_fastpath_pods = _kubectl(
                "-n",
                SYSTEM_NS,
                "get",
                "pods",
                "-l",
                "app=fast-sandbox-fastpath",
                "--field-selector=status.phase=Running",
                "-o",
                "jsonpath={.items[*].metadata.name}",
            ).split()
            assert len(initial_fastpath_pods) == 1, (
                f"Expected 1 initial FastPath pod to pin gRPC channels, got {initial_fastpath_pods}"
            )
            victim_fastpath_pod = initial_fastpath_pods[0]

            _kubectl(
                "-n",
                SYSTEM_NS,
                "scale",
                "deploy/fast-sandbox-fastpath",
                "--replicas=2",
            )
            _kubectl(
                "-n",
                SYSTEM_NS,
                "rollout",
                "status",
                "deploy/fast-sandbox-fastpath",
                "--timeout=120s",
            )
            scaled_fastpath_pods = _kubectl(
                "-n",
                SYSTEM_NS,
                "get",
                "pods",
                "-l",
                "app=fast-sandbox-fastpath",
                "--field-selector=status.phase=Running",
                "-o",
                "jsonpath={.items[*].metadata.name}",
            ).split()
            assert (
                len(scaled_fastpath_pods) >= 2
                and victim_fastpath_pod in scaled_fastpath_pods
            ), f"Expected victim {victim_fastpath_pod} + standby in {scaled_fastpath_pods}"

            # 3) Force-kill BOTH the active Controller leader and the pinned FastPath Pod
            # while driving real FastPath gRPC RPCs (renew -> GetSandbox/UpdateExpiration)
            # alongside control-plane CR reads.
            renew_success_after_kill = 0

            async def _continuous_probes() -> None:
                nonlocal renew_success_after_kill
                for idx in range(12):
                    try:
                        info = await mgr_a.get_sandbox_info(sbx_before.id)
                        assert info.id == sbx_before.id
                        await sbx_before.renew(timedelta(minutes=17 + idx))
                        if idx >= 2:
                            renew_success_after_kill += 1
                    except SandboxApiException as exc:
                        # Transient 503/429 during FastPath TCP reset / GOAWAY reconnect is expected; 500 is not.
                        assert exc.status_code in (429, 503), (
                            f"Unexpected error during HA failover: {exc}"
                        )
                    await asyncio.sleep(0.35)

            probe_task = asyncio.create_task(_continuous_probes())
            await asyncio.sleep(0.2)
            _kubectl(
                "-n",
                SYSTEM_NS,
                "delete",
                "pod",
                leader_pod,
                victim_fastpath_pod,
                "--grace-period=0",
                "--force",
                check=False,
            )
            await probe_task

            # 4) Verify Lease elects a NEW Controller leader.
            def _new_leader_elected() -> str | None:
                holder = _kubectl(
                    "-n",
                    SYSTEM_NS,
                    "get",
                    "lease",
                    LEADER_LEASE_NAME,
                    "-o",
                    "jsonpath={.spec.holderIdentity}",
                    check=False,
                )
                if holder and holder != holder_before:
                    return holder
                return None

            holder_after = await _wait_until(
                _new_leader_elected,
                45.0,
                f"Controller Lease failover away from {holder_before}",
            )
            logger.info(
                "Controller Lease failed over cleanly: %s -> %s",
                holder_before,
                holder_after,
            )

            # 5) Verify BOTH sync FastPath gRPC (renew) and async grpc.aio (create_from_template)
            # reconnected cleanly to the surviving FastPath replica.
            renew_recovered = renew_success_after_kill > 0
            if not renew_recovered:
                deadline_renew = time.monotonic() + 30.0
                while time.monotonic() < deadline_renew:
                    try:
                        await sbx_before.renew(timedelta(minutes=30))
                        renew_recovered = True
                        break
                    except SandboxApiException as exc:
                        assert exc.status_code in (429, 503), (
                            f"Unexpected post-failover renew status {exc.status_code}: {exc}"
                        )
                        await asyncio.sleep(1.0)
            assert renew_recovered, "Sync FastPath gRPC channel did not recover after active peer pod deletion"
            deadline = time.monotonic() + 60.0
            last_exc: Exception | None = None
            while time.monotonic() < deadline:
                try:
                    sbx_after = await Sandbox.create_from_template(
                        tpl_a,
                        timeout=timedelta(minutes=15),
                        ready_timeout=timedelta(seconds=90),
                        secure_access=True,
                        connection_config=cfg_a,
                        metadata={"ha": "after-failover"},
                    )
                    break
                except SandboxApiException as exc:
                    assert exc.status_code in (429, 503), (
                        f"Unexpected post-failover create status {exc.status_code}: {exc}"
                    )
                    last_exc = exc
                    await asyncio.sleep(1.0)
            assert sbx_after is not None, (
                f"Post-failover Sandbox.create did not recover: {last_exc}"
            )

            res_surviving = await sbx_before.commands.run(
                "echo ha-surviving-ok"
            )
            assert res_surviving.error is None
            assert "ha-surviving-ok" in res_surviving.logs.stdout[0].text

            res_after = await sbx_after.commands.run("echo ha-after-ok")
            assert res_after.error is None
            assert "ha-after-ok" in res_after.logs.stdout[0].text
        finally:
            await _kill_and_wait_gone(
                mgr_a, sbx_after.id if sbx_after else None
            )
            await _kill_and_wait_gone(
                mgr_a, sbx_before.id if sbx_before else None
            )
            await _delete_template_best_effort(TENANT_A_KEY, tpl_a)
            await mgr_a.close()
            await cfg_a.close_transport_if_owned()
