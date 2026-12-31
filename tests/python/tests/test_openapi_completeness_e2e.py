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
"""Full-contract async E2E coverage for remaining public OpenAPI endpoints and fragile paths.

Consolidates language-agnostic OpenAPI method and edge-case coverage into the
primary Python async E2E suite without extending the public OpenAPI specs:
- Control-plane: PATCH /sandboxes/{id}/metadata, API key 401 + X-Request-ID,
  GET /credential-vault/jwks/{kid}, client-disconnect create resilience,
  /sandboxes/{id}/networkpolicy (GET/PATCH/DELETE + ?dropEstablished=true), and
  /sandboxes/{id}/credential-vault (POST/GET/PATCH/DELETE + /credentials + /bindings).
- Egress sidecar: GET/DELETE /credential-vault, GET /credential-vault/credentials[/{name}],
  GET /credential-vault/bindings[/{name}], and ?dropEstablished=true on /policy.
- Execd: CreateSandboxRequest.lifecycle + GET /v1/lifecycle/status, POST /command
  (argv, command+argv conflict, uid/gid, timeout, X-Request-Id -> SANDBOX_REQUEST_ID),
  GET /command/{id}/logs cursor tailing, GET /directories/list (depth/symlinks),
  GET /files/download (Range+offset 400, 416, If-Range, 304, 412), all 12
  /v1/filesystem/{uid}/{gid}/* endpoints, GET /metrics/watch SSE stream, and
  out-of-spec /pty HTTP + WebSocket interactive smoke.
"""

from __future__ import annotations

import asyncio
import base64
import json
import os
import struct
import time
from datetime import datetime, timedelta, timezone
from email.utils import format_datetime
from urllib.parse import quote, urlsplit
from uuid import uuid4

import httpx
import pytest
from opensandbox import Sandbox, SandboxManager
from opensandbox._httpx import non_closing_async_transport
from opensandbox.constants import DEFAULT_EGRESS_PORT, DEFAULT_EXECD_PORT
from opensandbox.exceptions import SandboxApiException
from opensandbox.models.execd import RunCommandOpts
from opensandbox.models.filesystem import (
    ContentReplaceEntry,
    DirectoryListEntry,
    MoveEntry,
    SearchEntry,
    SetPermissionEntry,
    WriteEntry,
)
from opensandbox.models.sandboxes import (
    Credential,
    CredentialBinding,
    CredentialMutationSet,
    CredentialProxyConfig,
    LifecycleHook,
    NetworkPolicy,
    NetworkRule,
    PeriodicLifecycleHook,
    SandboxEndpoint,
    SandboxImageSpec,
    SandboxLifecycle,
)
from opensandbox.services import WatchFilesystem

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

pytestmark = [pytest.mark.e2e]


def _server_base_url() -> str:
    return f"{TEST_PROTOCOL}://{TEST_DOMAIN}"


def _server_auth_headers(*, api_key: str | None = TEST_API_KEY) -> dict[str, str]:
    if not api_key:
        return {}
    return {"OPEN-SANDBOX-API-KEY": api_key}


def _endpoint_url(endpoint: SandboxEndpoint, path: str) -> str:
    base = f"{TEST_PROTOCOL}://{endpoint.endpoint.rstrip('/')}"
    rel = path.lstrip("/")
    return f"{base}/{rel}"


def _ws_mask_frame(opcode: int, payload: bytes) -> bytes:
    mask_key = os.urandom(4)
    header = bytearray([0x80 | (opcode & 0x0F)])
    length = len(payload)
    if length < 126:
        header.append(0x80 | length)
    elif length < 65536:
        header.append(0x80 | 126)
        header.extend(struct.pack("!H", length))
    else:
        header.append(0x80 | 127)
        header.extend(struct.pack("!Q", length))
    header.extend(mask_key)
    masked = bytes(b ^ mask_key[i % 4] for i, b in enumerate(payload))
    return bytes(header) + masked


async def _ws_read_frame(reader: asyncio.StreamReader) -> tuple[int, bytes]:
    first_two = await reader.readexactly(2)
    opcode = first_two[0] & 0x0F
    masked = bool(first_two[1] & 0x80)
    length = first_two[1] & 0x7F
    if length == 126:
        length = struct.unpack("!H", await reader.readexactly(2))[0]
    elif length == 127:
        length = struct.unpack("!Q", await reader.readexactly(8))[0]
    mask_key = await reader.readexactly(4) if masked else b""
    payload = await reader.readexactly(length) if length else b""
    if masked:
        payload = bytes(b ^ mask_key[i % 4] for i, b in enumerate(payload))
    return opcode, payload


async def _pty_websocket_roundtrip(
    url: str,
    headers: dict[str, str],
    marker: str,
) -> str:
    parsed = urlsplit(url)
    host = parsed.hostname or "127.0.0.1"
    port = parsed.port or (443 if parsed.scheme == "https" else 80)
    base_target = parsed.path or "/"
    if parsed.query:
        base_target = f"{base_target}?{parsed.query}"

    last_err: Exception | None = None
    for attempt in range(4):
        target = base_target
        if attempt > 0:
            sep = "&" if "?" in target else "?"
            target = f"{target}{sep}takeover=1"
        try:
            reader, writer = await asyncio.wait_for(
                asyncio.open_connection(host, port),
                timeout=20.0,
            )
        except (TimeoutError, OSError) as exc:
            last_err = exc
            if attempt < 3:
                await asyncio.sleep(1.0)
                continue
            raise
        try:
            ws_key = base64.b64encode(os.urandom(16)).decode("ascii")
            req_headers = {
                "Host": parsed.netloc,
                "Upgrade": "websocket",
                "Connection": "Upgrade",
                "Sec-WebSocket-Key": ws_key,
                "Sec-WebSocket-Version": "13",
            }
            for k, v in headers.items():
                if k.lower() not in {"host", "upgrade", "connection"}:
                    req_headers[k] = v

            lines = [f"GET {target} HTTP/1.1"] + [
                f"{k}: {v}" for k, v in req_headers.items()
            ]
            writer.write(("\r\n".join(lines) + "\r\n\r\n").encode("utf-8"))
            await writer.drain()

            status_line = (
                await asyncio.wait_for(reader.readline(), timeout=20.0)
            ).decode("latin-1")
            assert " 101 " in status_line, (
                f"Expected WebSocket 101 upgrade, got {status_line!r}"
            )
            while True:
                hdr_line = await asyncio.wait_for(reader.readline(), timeout=20.0)
                if hdr_line in (b"\r\n", b"\n", b""):
                    break

            # Send resize control frame (text) and stdin command frame (binary prefix 0x00).
            resize_payload = json.dumps(
                {"type": "resize", "cols": 100, "rows": 30}
            ).encode("utf-8")
            writer.write(_ws_mask_frame(0x1, resize_payload))
            stdin_payload = b"\x00" + f"echo {marker}\n".encode()
            writer.write(_ws_mask_frame(0x2, stdin_payload))
            await writer.drain()

            collected: list[str] = []
            deadline = time.monotonic() + 15.0
            while time.monotonic() < deadline:
                opcode, payload = await asyncio.wait_for(
                    _ws_read_frame(reader),
                    timeout=max(0.5, deadline - time.monotonic()),
                )
                if opcode == 0x9:  # Ping -> Pong
                    writer.write(_ws_mask_frame(0xA, payload))
                    await writer.drain()
                    continue
                if opcode == 0x8:  # Close
                    break
                if opcode == 0x2 and payload:
                    # 0x01 = BinStdout, 0x02 = BinStderr, 0x03 = BinReplay ([8B offset][bytes])
                    if payload[0] in (0x01, 0x02):
                        collected.append(payload[1:].decode("utf-8", errors="replace"))
                    elif payload[0] == 0x03 and len(payload) >= 9:
                        collected.append(payload[9:].decode("utf-8", errors="replace"))
                    joined = "".join(collected)
                    if marker in joined:
                        writer.write(_ws_mask_frame(0x8, b""))
                        await writer.drain()
                        return joined
            pytest.fail(
                f"Did not observe PTY stdout marker {marker!r}; collected={''.join(collected)!r}"
            )
        except (TimeoutError, OSError) as exc:
            last_err = exc
            if attempt < 3:
                await asyncio.sleep(1.0)
                continue
            raise
        finally:
            writer.close()
            try:
                await writer.wait_closed()
            except Exception:
                pass
    raise AssertionError(f"PTY WebSocket failed after retries: {last_err}")


@pytest.mark.asyncio
class TestLifecycleMetadataAuthAndJwksE2E:
    """Control-plane metadata patch, API key 401, public JWKS, and disconnect handling."""

    async def test_patch_metadata_auth_401_and_public_jwks(self) -> None:
        config = create_connection_config()
        manager = await SandboxManager.create(connection_config=config)
        sandbox: Sandbox | None = None

        try:
            async with httpx.AsyncClient(
                base_url=_server_base_url(),
                timeout=15.0,
                trust_env=False,
            ) as raw_client:
                # 1. Auth enforcement + X-Request-ID echo when server auth is active.
                probe_unauth = await raw_client.get(
                    "/v1/sandboxes",
                    headers={"X-Request-ID": "req-missing-key-e2e"},
                )
                if probe_unauth.status_code == 401:
                    assert probe_unauth.headers.get("x-request-id") == "req-missing-key-e2e"
                    assert probe_unauth.json()["code"] == "MISSING_API_KEY"

                    wrong_key = await raw_client.get(
                        "/v1/sandboxes",
                        headers={
                            "OPEN-SANDBOX-API-KEY": f"invalid-{uuid4().hex}",
                            "X-Request-ID": "req-wrong-key-e2e",
                        },
                    )
                    assert wrong_key.status_code == 401
                    assert wrong_key.headers.get("x-request-id") == "req-wrong-key-e2e"

                # 2. Public GET /v1/credential-vault/jwks/{kid}: valid-grammar unknown kids
                # must bypass AuthMiddleware (never 401) and return 404.
                unknown_sidecar_kid = (
                    f"sbx.docker.missing-{uuid4().hex[:8]}.{uuid4().hex[:12]}"
                )
                jwks_resp = await raw_client.get(
                    f"/v1/credential-vault/jwks/{unknown_sidecar_kid}"
                )
                assert jwks_resp.status_code == 404, jwks_resp.text

                unknown_pool_kid = f"pool.missing-{uuid4().hex[:8]}.v1"
                pool_jwks_resp = await raw_client.get(
                    f"/v1/credential-vault/jwks/{unknown_pool_kid}"
                )
                assert pool_jwks_resp.status_code == 404, pool_jwks_resp.text

                # Off-grammar kid must NOT match the public JWKS auth exemption.
                bad_kid_resp = await raw_client.get(
                    "/v1/credential-vault/jwks/invalid$kid"
                )
                if probe_unauth.status_code == 401:
                    assert bad_kid_resp.status_code == 401
                else:
                    assert bad_kid_resp.status_code in (400, 404)

                # On non-Kubernetes runtimes, /v1/pools remains mounted outside OpenAPI and returns 501.
                if not is_kubernetes_runtime():
                    pools_resp = await raw_client.get(
                        "/v1/pools",
                        headers=_server_auth_headers(),
                    )
                    assert pools_resp.status_code == 501

            # 3. PATCH /v1/sandboxes/{id}/metadata (upsert, replace, null delete, empty no-op, reserved prefix 400).
            sandbox = await Sandbox.create(
                image=SandboxImageSpec(get_sandbox_image()),
                resource=get_e2e_sandbox_resource(),
                connection_config=config,
                timeout=timedelta(minutes=5),
                ready_timeout=timedelta(seconds=90),
                metadata={"tag": "meta-e2e", "keep": "initial"},
                secure_access=is_secure_access_verifiable(),
            )

            added = await sandbox.patch_metadata({"team": "platform", "stage": "v1"})
            assert added.metadata == {
                "tag": "meta-e2e",
                "keep": "initial",
                "team": "platform",
                "stage": "v1",
            }

            updated = await manager.patch_sandbox_metadata(
                sandbox.id,
                {"stage": "v2", "keep": None},
            )
            assert updated.metadata == {
                "tag": "meta-e2e",
                "team": "platform",
                "stage": "v2",
            }

            noop = await sandbox.patch_metadata({})
            assert noop.metadata == updated.metadata

            fetched = await sandbox.get_info()
            assert fetched.metadata == updated.metadata

            with pytest.raises(SandboxApiException) as reserved_err:
                await sandbox.patch_metadata({"opensandbox.io/reserved": "blocked"})
            assert reserved_err.value.status_code == 400
        finally:
            if sandbox is not None:
                try:
                    await sandbox.destroy()
                except Exception:
                    pass
            await manager.close()

    async def test_aborted_create_does_not_wedge_server(self) -> None:
        """Aborting a POST /v1/sandboxes client stream mid-flight must not break server health or leak untrackable state."""
        abort_tag = f"aborted-create-{uuid4().hex[:10]}"
        config = create_connection_config()
        manager = await SandboxManager.create(connection_config=config)
        try:
            aborted = False
            committed_id: str | None = None
            async with httpx.AsyncClient(
                base_url=_server_base_url(),
                headers=_server_auth_headers(),
                timeout=httpx.Timeout(connect=5.0, read=0.01, write=5.0, pool=5.0),
                trust_env=False,
            ) as short_client:
                try:
                    created = await short_client.post(
                        "/v1/sandboxes",
                        json={
                            "image": {"uri": get_sandbox_image()},
                            "timeout": 120,
                            "resourceLimits": get_e2e_sandbox_resource(),
                            "entrypoint": ["tail", "-f", "/dev/null"],
                            "metadata": {"abort_tag": abort_tag},
                        },
                    )
                    if created.status_code in {200, 201, 202}:
                        committed_id = created.json().get("id")
                except httpx.TimeoutException:
                    aborted = True

            if committed_id:
                try:
                    await manager.kill_sandbox(committed_id)
                except Exception:
                    pass

            if aborted:
                # Allow any in-flight container/workload creation to materialize before
                # confirming disconnect-rollback quiescence across consecutive polls.
                from opensandbox.models.sandboxes import SandboxFilter

                await asyncio.sleep(1.5)
                deadline = time.monotonic() + 30.0
                leaked_ids: list[str] = []
                consecutive_empty = 0
                while time.monotonic() < deadline:
                    listed = await manager.list_sandbox_infos(
                        SandboxFilter(metadata={"abort_tag": abort_tag}, page=1, page_size=20)
                    )
                    active = [
                        s.id
                        for s in listed.sandbox_infos
                        if s.status.state not in {"Stopping", "Terminated", "Failed"}
                    ]
                    if not active:
                        leaked_ids = []
                        consecutive_empty += 1
                        if consecutive_empty >= 2:
                            break
                        await asyncio.sleep(0.5)
                        continue
                    consecutive_empty = 0
                    leaked_ids = active
                    await asyncio.sleep(1.0)

                for leaked_id in leaked_ids:
                    try:
                        await manager.kill_sandbox(leaked_id)
                    except Exception:
                        pass
                assert not leaked_ids, (
                    f"aborted create leaked active sandboxes after rollback window: {leaked_ids}"
                )

            async with httpx.AsyncClient(
                base_url=_server_base_url(), timeout=10.0, trust_env=False
            ) as health_client:
                health = await health_client.get("/health")
                assert health.status_code == 200
        finally:
            await manager.close()


@pytest.mark.asyncio
class TestControlPlaneAndSidecarEgressVaultE2E:
    """Complete sidecar + control-plane NetworkPolicy and Credential Vault OpenAPI surface."""

    async def test_network_policy_drop_established_and_credential_vault_full_surface(
        self,
    ) -> None:
        config = create_connection_config()
        sandbox = await Sandbox.create(
            image=SandboxImageSpec(get_sandbox_image()),
            resource=get_e2e_sandbox_resource(),
            connection_config=config,
            timeout=timedelta(minutes=5),
            ready_timeout=timedelta(seconds=90),
            network_policy=NetworkPolicy(
                defaultAction="deny",
                egress=[
                    NetworkRule(action="allow", target="1.1.1.1", ports=[443]),
                    NetworkRule(action="allow", target="example.com"),
                ],
            ),
            credential_proxy=CredentialProxyConfig(enabled=True),
            secure_access=is_secure_access_verifiable(),
        )

        special_cred_name = "team:api.token_v1"
        special_bind_name = "team:bind.api_v1"
        secret_alpha = "super-secret-alpha-material"
        secret_beta = "super-secret-beta-material"

        try:
            # --- Part A: Sidecar Credential Vault complete surface (egress-api.yaml) ---
            # Names containing '/' must be rejected with HTTP 400.
            with pytest.raises(SandboxApiException) as slash_err:
                await sandbox.credential_vault.create(
                    credentials=[
                        Credential(
                            name="team/invalid-slash",
                            source={"value": secret_alpha},
                        )
                    ],
                    bindings=[],
                )
            assert slash_err.value.status_code == 400

            created = await sandbox.credential_vault.create(
                credentials=[
                    Credential(name="primary", source={"value": secret_alpha}),
                    Credential(name=special_cred_name, source={"value": secret_beta}),
                ],
                bindings=[
                    CredentialBinding(
                        name=special_bind_name,
                        match={
                            "schemes": ["https"],
                            "hosts": ["example.com"],
                            "methods": ["GET"],
                            "paths": ["/v1/*"],
                        },
                        auth={"type": "bearer", "credential": special_cred_name},
                    )
                ],
            )
            assert created.revision == 1
            assert secret_alpha not in created.model_dump_json(by_alias=True)
            assert secret_beta not in created.model_dump_json(by_alias=True)

            # Duplicate POST must return 409 Conflict.
            with pytest.raises(SandboxApiException) as dup_err:
                await sandbox.credential_vault.create(
                    credentials=[Credential(name="dup", source={"value": "x"})],
                    bindings=[],
                )
            assert dup_err.value.status_code == 409

            # GET /credential-vault
            fetched_vault = await sandbox.credential_vault.get()
            assert fetched_vault.revision == 1
            assert {c.name for c in fetched_vault.credentials} == {
                "primary",
                special_cred_name,
            }
            assert [b.name for b in fetched_vault.bindings] == [special_bind_name]

            # GET /credential-vault/credentials & /credentials/{credential_name}
            creds = await sandbox.credential_vault.list_credentials()
            assert {c.name for c in creds} == {"primary", special_cred_name}
            special_cred = await sandbox.credential_vault.get_credential(special_cred_name)
            assert special_cred.name == special_cred_name
            assert secret_beta not in special_cred.model_dump_json(by_alias=True)

            with pytest.raises(SandboxApiException) as missing_cred_err:
                await sandbox.credential_vault.get_credential("nonexistent-cred")
            assert missing_cred_err.value.status_code == 404

            # GET /credential-vault/bindings & /bindings/{binding_name}
            bindings = await sandbox.credential_vault.list_bindings()
            assert [b.name for b in bindings] == [special_bind_name]
            special_bind = await sandbox.credential_vault.get_binding(special_bind_name)
            assert special_bind.name == special_bind_name
            assert special_bind.auth is not None
            assert special_bind.auth.type == "bearer"
            assert special_bind.auth.credential is None

            with pytest.raises(SandboxApiException) as missing_bind_err:
                await sandbox.credential_vault.get_binding("nonexistent-binding")
            assert missing_bind_err.value.status_code == 404

            # PATCH /credential-vault + stale expectedRevision conflict
            patched_vault = await sandbox.credential_vault.patch(
                expected_revision=1,
                credentials=CredentialMutationSet(
                    add=[Credential(name="added", source={"value": "added-secret"})]
                ),
            )
            assert patched_vault.revision == 2

            with pytest.raises(SandboxApiException) as stale_rev_err:
                await sandbox.credential_vault.patch(
                    expected_revision=1,
                    credentials=CredentialMutationSet(delete=["added"]),
                )
            assert stale_rev_err.value.status_code in (409, 412)

            # DELETE /credential-vault -> subsequent GET returns 404 Not Found
            await sandbox.credential_vault.delete()
            with pytest.raises(SandboxApiException) as deleted_vault_err:
                await sandbox.credential_vault.get()
            assert deleted_vault_err.value.status_code == 404

            # Sidecar ?dropEstablished=true on PATCH /policy & DELETE /policy
            egress_ep = await sandbox.get_endpoint(DEFAULT_EGRESS_PORT)
            egress_headers = egress_ep.build_request_headers(config)
            async with httpx.AsyncClient(
                headers=egress_headers, timeout=30.0, trust_env=False
            ) as sidecar_http:
                sidecar_patch = await sidecar_http.patch(
                    f"{_endpoint_url(egress_ep, '/policy')}?dropEstablished=true",
                    json=[{"action": "allow", "target": "8.8.8.8", "ports": [443]}],
                )
                assert sidecar_patch.status_code in (200, 501), sidecar_patch.text
                if sidecar_patch.status_code == 200:
                    payload = sidecar_patch.json()
                    assert isinstance(payload.get("droppedEstablished"), int)
                    assert payload["droppedEstablished"] >= 0

                sidecar_del = await sidecar_http.request(
                    "DELETE",
                    f"{_endpoint_url(egress_ep, '/policy')}?dropEstablished=true",
                    json=["8.8.8.8"],
                )
                assert sidecar_del.status_code in (200, 501), sidecar_del.text

            # --- Part B: Control-plane /v1/sandboxes/{id}/networkpolicy & /credential-vault/* ---
            async with httpx.AsyncClient(
                base_url=_server_base_url(),
                headers=_server_auth_headers(),
                timeout=30.0,
                trust_env=False,
            ) as cp_http:
                # Control-plane GET / PATCH (?dropEstablished=true) / DELETE (?dropEstablished=true) networkpolicy
                np_get = await cp_http.get(
                    f"/v1/sandboxes/{sandbox.id}/networkpolicy"
                )
                assert np_get.status_code == 200, np_get.text
                assert np_get.json()["policy"]["defaultAction"] == "deny"

                np_patch = await cp_http.patch(
                    f"/v1/sandboxes/{sandbox.id}/networkpolicy?dropEstablished=true",
                    json=[{"action": "allow", "target": "9.9.9.9", "ports": [443]}],
                )
                assert np_patch.status_code in (200, 501), np_patch.text
                if np_patch.status_code == 200:
                    assert isinstance(np_patch.json().get("droppedEstablished"), int)

                np_del = await cp_http.request(
                    "DELETE",
                    f"/v1/sandboxes/{sandbox.id}/networkpolicy?dropEstablished=true",
                    json=["9.9.9.9", "nonexistent.invalid"],
                )
                assert np_del.status_code in (200, 501), np_del.text

                # Control-plane Credential Vault 8 routes: POST, GET, /credentials,
                # /credentials/{name}, /bindings, /bindings/{name}, PATCH, DELETE.
                cp_vault_base = f"/v1/sandboxes/{sandbox.id}/credential-vault"
                cp_create = await cp_http.post(
                    cp_vault_base,
                    json={
                        "credentials": [
                            {
                                "name": special_cred_name,
                                "source": {"type": "inline", "value": secret_alpha},
                            }
                        ],
                        "bindings": [
                            {
                                "name": special_bind_name,
                                "match": {
                                    "schemes": ["https"],
                                    "hosts": ["example.com"],
                                    "methods": ["GET"],
                                    "paths": ["/cp/*"],
                                },
                                "auth": {
                                    "type": "bearer",
                                    "credential": special_cred_name,
                                },
                            }
                        ],
                    },
                )
                assert cp_create.status_code == 201, cp_create.text
                assert secret_alpha not in cp_create.text
                cp_rev = cp_create.json()["revision"]

                cp_get = await cp_http.get(cp_vault_base)
                assert cp_get.status_code == 200
                assert cp_get.json()["revision"] == cp_rev

                cp_list_creds = await cp_http.get(f"{cp_vault_base}/credentials")
                assert cp_list_creds.status_code == 200
                assert [
                    item["name"] for item in cp_list_creds.json()["credentials"]
                ] == [special_cred_name]

                encoded_cred = quote(special_cred_name, safe="")
                cp_get_cred = await cp_http.get(
                    f"{cp_vault_base}/credentials/{encoded_cred}"
                )
                assert cp_get_cred.status_code == 200, cp_get_cred.text
                assert cp_get_cred.json()["name"] == special_cred_name

                cp_missing_cred = await cp_http.get(
                    f"{cp_vault_base}/credentials/does-not-exist"
                )
                assert cp_missing_cred.status_code == 404

                cp_list_binds = await cp_http.get(f"{cp_vault_base}/bindings")
                assert cp_list_binds.status_code == 200
                assert [
                    item["name"] for item in cp_list_binds.json()["bindings"]
                ] == [special_bind_name]

                encoded_bind = quote(special_bind_name, safe="")
                cp_get_bind = await cp_http.get(
                    f"{cp_vault_base}/bindings/{encoded_bind}"
                )
                assert cp_get_bind.status_code == 200, cp_get_bind.text
                assert cp_get_bind.json()["name"] == special_bind_name

                cp_missing_bind = await cp_http.get(
                    f"{cp_vault_base}/bindings/does-not-exist"
                )
                assert cp_missing_bind.status_code == 404

                cp_patch = await cp_http.patch(
                    cp_vault_base,
                    json={
                        "expectedRevision": cp_rev,
                        "credentials": {
                            "add": [
                                {
                                    "name": "cp-extra",
                                    "source": {"type": "inline", "value": secret_beta},
                                }
                            ]
                        },
                    },
                )
                assert cp_patch.status_code == 200, cp_patch.text
                assert cp_patch.json()["revision"] == cp_rev + 1

                cp_stale = await cp_http.patch(
                    cp_vault_base,
                    json={
                        "expectedRevision": cp_rev,
                        "credentials": {"delete": ["cp-extra"]},
                    },
                )
                assert cp_stale.status_code in (409, 412)

                cp_del = await cp_http.delete(cp_vault_base)
                assert cp_del.status_code == 204
        finally:
            await sandbox.destroy()

    async def test_egress_env_routing_and_reserved_var_validation(self) -> None:
        """Verify OPENSANDBOX_EGRESS_* env routing to sidecar and 400 validation for disallowed vars."""
        config = create_connection_config()

        # 1. Reserved OPENSANDBOX_EGRESS_RULES in env must be rejected with 400.
        with pytest.raises(SandboxApiException) as rules_err:
            bad = await Sandbox.create(
                image=SandboxImageSpec(get_sandbox_image()),
                resource=get_e2e_sandbox_resource(),
                connection_config=config,
                env={"OPENSANDBOX_EGRESS_RULES": "should-be-rejected"},
                network_policy=NetworkPolicy(defaultAction="allow"),
            )
            await bad.destroy()
        assert rules_err.value.status_code == 400

        # 2. OPENSANDBOX_EGRESS_MITMPROXY_SSL_INSECURE with credentialProxy.enabled must return 400.
        with pytest.raises(SandboxApiException) as ssl_err:
            bad_ssl = await Sandbox.create(
                image=SandboxImageSpec(get_sandbox_image()),
                resource=get_e2e_sandbox_resource(),
                connection_config=config,
                env={"OPENSANDBOX_EGRESS_MITMPROXY_SSL_INSECURE": "true"},
                network_policy=NetworkPolicy(defaultAction="allow"),
                credential_proxy=CredentialProxyConfig(enabled=True),
            )
            await bad_ssl.destroy()
        assert ssl_err.value.status_code == 400

        # 3. Allowed OPENSANDBOX_EGRESS_LOG_LEVEL routes to sidecar without leaking into workload container.
        sandbox = await Sandbox.create(
            image=SandboxImageSpec(get_sandbox_image()),
            resource=get_e2e_sandbox_resource(),
            connection_config=config,
            timeout=timedelta(minutes=3),
            ready_timeout=timedelta(seconds=90),
            env={
                "OPENSANDBOX_EGRESS_LOG_LEVEL": "debug",
                "REGULAR_WORKLOAD_VAR": "kept-in-workload",
            },
            network_policy=NetworkPolicy(defaultAction="allow"),
            secure_access=is_secure_access_verifiable(),
        )
        try:
            check = await sandbox.commands.run(
                '/bin/sh -c \'printf "%s|%s" "${OPENSANDBOX_EGRESS_LOG_LEVEL:-__unset__}" "${REGULAR_WORKLOAD_VAR:-}"\''
            )
            assert check.error is None
            assert (
                "".join(m.text for m in check.logs.stdout)
                == "__unset__|kept-in-workload"
            )
        finally:
            await sandbox.destroy()


@pytest.mark.asyncio
class TestExecdIdentityFilesystemMetricsLifecycleAndPtyE2E:
    """Execd identity-scoped filesystem, lifecycle hooks, metrics SSE, command/download edge cases, and PTY."""

    sandbox: Sandbox | None = None
    connection_config = None
    execd_init_enabled: bool = True

    @pytest.fixture(scope="class", autouse=True)
    async def _setup_sandbox(self, request):
        cls = request.cls
        cls.connection_config = create_connection_config()
        cls.execd_init_enabled = (
            os.getenv("E2E_EXECD_RUN_AS_INIT", "true").strip().lower() != "false"
        )
        lifecycle = (
            SandboxLifecycle(
                pre_start=LifecycleHook(
                    command=[
                        "/bin/sh",
                        "-c",
                        "printf 'prestart-ready' > /tmp/osb-lifecycle-prestart.txt",
                    ],
                    timeout_seconds=30,
                ),
                periodic=[
                    PeriodicLifecycleHook(
                        name="heartbeat",
                        schedule="@every 1s",
                        command=[
                            "/bin/sh",
                            "-c",
                            "printf 'tick' > /tmp/osb-lifecycle-periodic.txt",
                        ],
                        timeout_seconds=10,
                    )
                ],
            )
            if cls.execd_init_enabled
            else None
        )
        cls.sandbox = await Sandbox.create(
            image=SandboxImageSpec(get_sandbox_image()),
            resource=get_e2e_sandbox_resource(),
            connection_config=cls.connection_config,
            timeout=timedelta(minutes=15),
            ready_timeout=timedelta(seconds=90),
            lifecycle=lifecycle,
            secure_access=is_secure_access_verifiable(),
        )
        try:
            yield
        finally:
            if cls.sandbox is not None:
                try:
                    await cls.sandbox.destroy()
                except Exception:
                    pass
            cls.sandbox = None
            cls.connection_config = None

    @pytest.mark.order(1)
    async def test_pty_session_http_and_websocket_smoke(self) -> None:
        """Exercise out-of-spec /pty HTTP + WebSocket routes before any SSE watch streams."""
        assert self.sandbox is not None
        execd_ep = await self.sandbox.get_endpoint(DEFAULT_EXECD_PORT)
        headers = execd_ep.build_request_headers(self.connection_config)

        async with httpx.AsyncClient(
            headers=headers,
            timeout=30.0,
            trust_env=False,
            transport=non_closing_async_transport(
                self.sandbox.connection_config.transport
            ),
        ) as pty_client:
            create_pty = await pty_client.post(
                _endpoint_url(execd_ep, "/pty"),
                json={"cwd": "/tmp"},
            )
            assert create_pty.status_code == 201, create_pty.text
            session_id = create_pty.json()["session_id"]
            assert isinstance(session_id, str) and session_id

            try:
                status_before = await pty_client.get(
                    _endpoint_url(execd_ep, f"/pty/{session_id}")
                )
                assert status_before.status_code == 200
                assert status_before.json()["session_id"] == session_id

                ws_url = _endpoint_url(execd_ep, f"/pty/{session_id}/ws")
                marker = f"pty-ws-ok-{uuid4().hex[:8]}"
                output = await _pty_websocket_roundtrip(ws_url, headers, marker)
                assert marker in output
            finally:
                del_pty = await pty_client.delete(
                    _endpoint_url(execd_ep, f"/pty/{session_id}")
                )
                assert del_pty.status_code in (200, 204)

            after_del = await pty_client.get(
                _endpoint_url(execd_ep, f"/pty/{session_id}")
            )
            assert after_del.status_code == 404

    @pytest.mark.order(2)
    async def test_lifecycle_hooks_and_status_endpoint(self) -> None:
        assert self.sandbox is not None
        execd_ep = await self.sandbox.get_endpoint(DEFAULT_EXECD_PORT)
        headers = execd_ep.build_request_headers(self.connection_config)

        async with httpx.AsyncClient(
            headers=headers, timeout=20.0, trust_env=False
        ) as client:
            if not self.execd_init_enabled:
                resp = await client.get(_endpoint_url(execd_ep, "/v1/lifecycle/status"))
                assert resp.status_code == 200, resp.text
                assert resp.json().get("startup") == {"state": "succeeded"}
                return

            assert (
                await self.sandbox.files.read_file("/tmp/osb-lifecycle-prestart.txt")
                == "prestart-ready"
            )

            deadline = time.monotonic() + 15.0
            periodic_ready = False
            status_body: dict[str, object] = {}
            while time.monotonic() < deadline:
                resp = await client.get(_endpoint_url(execd_ep, "/v1/lifecycle/status"))
                assert resp.status_code == 200, resp.text
                status_body = resp.json()
                periodic_items = status_body.get("periodic") or []
                if (
                    isinstance(periodic_items, list)
                    and periodic_items
                    and periodic_items[0].get("lastExitCode") == 0
                ):
                    periodic_ready = True
                    break
                await asyncio.sleep(0.5)

            assert status_body.get("startup") == {"state": "succeeded"}
            pre_start = status_body.get("preStart")
            assert isinstance(pre_start, dict)
            assert pre_start.get("lastExitCode") == 0
            assert pre_start.get("consecutiveFailures") == 0
            assert periodic_ready, f"Periodic hook did not record completion: {status_body}"
            assert (
                await self.sandbox.files.read_file("/tmp/osb-lifecycle-periodic.txt")
                == "tick"
            )

    @pytest.mark.order(3)
    async def test_command_argv_uid_gid_timeout_request_id_and_cursor_logs(self) -> None:
        assert self.sandbox is not None
        execd_ep = await self.sandbox.get_endpoint(DEFAULT_EXECD_PORT)
        headers = execd_ep.build_request_headers(self.connection_config)

        # 1. argv mode must bypass shell expansion and preserve literal $HOME and spaces.
        literal_arg = "$HOME literal   with spaces"
        argv_exec = await self.sandbox.commands.run(
            ["/bin/sh", "-c", 'printf "%s" "$1"', "sh", literal_arg]
        )
        assert argv_exec.error is None
        assert "".join(m.text for m in argv_exec.logs.stdout) == literal_arg

        # 2. command + argv together must be rejected with HTTP 400.
        async with httpx.AsyncClient(
            headers=headers, timeout=20.0, trust_env=False
        ) as client:
            conflict_resp = await client.post(
                _endpoint_url(execd_ep, "/command"),
                json={"command": "echo hi", "argv": ["echo", "hi"]},
            )
            assert conflict_resp.status_code == 400

            # 3. X-Request-Id header must propagate into SANDBOX_REQUEST_ID inside the process.
            req_id = f"req-cmd-{uuid4().hex[:10]}"
            rid_resp = await client.post(
                _endpoint_url(execd_ep, "/command"),
                headers={"X-Request-Id": req_id},
                json={"command": 'printf "%s" "$SANDBOX_REQUEST_ID"'},
            )
            assert rid_resp.status_code == 200
            assert req_id in rid_resp.text

        # 4. uid / gid execution privilege drop.
        uid_exec = await self.sandbox.commands.run(
            ["/bin/sh", "-c", 'printf "%s:%s" "$(id -u)" "$(id -g)"'],
            opts=RunCommandOpts(uid=1000, gid=1000),
        )
        assert uid_exec.error is None
        assert "".join(m.text for m in uid_exec.logs.stdout) == "1000:1000"

        # 5. Server-enforced command timeout must terminate a sleeping process promptly.
        started = time.monotonic()
        timed_out = await self.sandbox.commands.run(
            "sleep 15",
            opts=RunCommandOpts(timeout=timedelta(seconds=1)),
        )
        elapsed = time.monotonic() - started
        assert elapsed < 10.0, f"Server command timeout did not fire promptly ({elapsed:.2f}s)"
        assert timed_out.error is not None

        # 6. Background command incremental log tailing via cursor.
        bg_exec = await self.sandbox.commands.run(
            "printf 'line-1\\n'; sleep 0.6; printf 'line-2\\n'",
            opts=RunCommandOpts(background=True),
        )
        assert bg_exec.id is not None

        deadline = time.monotonic() + 10.0
        first_logs = await self.sandbox.commands.get_background_command_logs(bg_exec.id)
        while "line-1" not in first_logs.content and time.monotonic() < deadline:
            await asyncio.sleep(0.1)
            first_logs = await self.sandbox.commands.get_background_command_logs(bg_exec.id)
        assert "line-1" in first_logs.content
        assert first_logs.cursor is not None and first_logs.cursor > 0

        while time.monotonic() < deadline:
            status = await self.sandbox.commands.get_command_status(bg_exec.id)
            if status.running is False:
                break
            await asyncio.sleep(0.2)

        if "line-2" not in first_logs.content:
            delta_logs = await self.sandbox.commands.get_background_command_logs(
                bg_exec.id, cursor=first_logs.cursor
            )
            assert "line-2" in delta_logs.content
            final_cursor = delta_logs.cursor
        else:
            final_cursor = first_logs.cursor

        assert final_cursor is not None
        empty_tail = await self.sandbox.commands.get_background_command_logs(
            bg_exec.id, cursor=final_cursor
        )
        assert empty_tail.content == ""

    @pytest.mark.order(4)
    async def test_standard_directory_list_and_download_conditional_semantics(
        self,
    ) -> None:
        assert self.sandbox is not None
        suffix = uuid4().hex[:8]
        base_dir = f"/tmp/dirlist-{suffix}"
        outside_dir = f"/tmp/dirlist-outside-{suffix}"
        setup = await self.sandbox.commands.run(
            f"mkdir -p {base_dir}/a_dir/deep {base_dir}/b_dir {outside_dir} && "
            f"printf 'hello' > {base_dir}/a_dir/deep/leaf.txt && "
            f"printf '0123456789' > {base_dir}/sample.bin && "
            f"printf 'secret' > {outside_dir}/hidden.txt && "
            f"ln -s {outside_dir} {base_dir}/z_link"
        )
        assert setup.error is None

        try:
            # 1. Standard GET /directories/list depth=1 vs depth=2 and symlink handling.
            depth1 = await self.sandbox.files.list_directory(
                DirectoryListEntry(path=base_dir, depth=1)
            )
            d1_paths = [entry.path for entry in depth1]
            assert d1_paths == sorted(d1_paths), "Directory entries must be lexically sorted"
            assert f"{base_dir}/a_dir/deep" not in d1_paths
            link_entries = [e for e in depth1 if e.path == f"{base_dir}/z_link"]
            assert len(link_entries) == 1
            assert link_entries[0].entry_type == "symlink"

            depth2 = await self.sandbox.files.list_directory(
                DirectoryListEntry(path=base_dir, depth=2)
            )
            d2_paths = [entry.path for entry in depth2]
            assert f"{base_dir}/a_dir/deep" in d2_paths
            assert not any(
                "hidden.txt" in p or p.startswith(f"{base_dir}/z_link/")
                for p in d2_paths
            ), "list_directory must not traverse symlinked directories"

            # Listing a path that is itself a symlink must fail with 400.
            with pytest.raises(SandboxApiException) as symlink_err:
                await self.sandbox.files.list_directory(
                    DirectoryListEntry(path=f"{base_dir}/z_link", depth=1)
                )
            assert symlink_err.value.status_code == 400

            # 2. GET /files/download HTTP conditional & range edge cases.
            execd_ep = await self.sandbox.get_endpoint(DEFAULT_EXECD_PORT)
            headers = execd_ep.build_request_headers(self.connection_config)
            download_url = _endpoint_url(execd_ep, "/files/download")
            sample_path = f"{base_dir}/sample.bin"

            async with httpx.AsyncClient(
                headers=headers, timeout=20.0, trust_env=False
            ) as client:
                # Simultaneous Range header + offset query parameter -> 400.
                conflict = await client.get(
                    download_url,
                    params={"path": sample_path, "offset": 1},
                    headers={"Range": "bytes=0-3"},
                )
                assert conflict.status_code == 400

                # Unsatisfiable Range -> 416 with Content-Range: bytes */10.
                unsatisfiable = await client.get(
                    download_url,
                    params={"path": sample_path},
                    headers={"Range": "bytes=99-150"},
                )
                assert unsatisfiable.status_code == 416
                assert unsatisfiable.headers.get("content-range") == "bytes */10"

                # Stale If-Range -> 200 full body instead of 206 partial content.
                stale_if_range = await client.get(
                    download_url,
                    params={"path": sample_path},
                    headers={"Range": "bytes=0-3", "If-Range": '"stale-etag"'},
                )
                assert stale_if_range.status_code == 200
                assert stale_if_range.content == b"0123456789"

                # Future If-Modified-Since -> 304 Not Modified.
                future_http_date = format_datetime(
                    datetime.now(timezone.utc) + timedelta(hours=1), usegmt=True
                )
                not_modified = await client.get(
                    download_url,
                    params={"path": sample_path},
                    headers={"If-Modified-Since": future_http_date},
                )
                assert not_modified.status_code == 304

                # Past If-Unmodified-Since -> 412 Precondition Failed.
                past_http_date = format_datetime(
                    datetime(2000, 1, 1, tzinfo=timezone.utc), usegmt=True
                )
                precond_failed = await client.get(
                    download_url,
                    params={"path": sample_path},
                    headers={"If-Unmodified-Since": past_http_date},
                )
                assert precond_failed.status_code == 412
        finally:
            await self.sandbox.commands.run(f"rm -rf {base_dir} {outside_dir}")

    @pytest.mark.order(5)
    async def test_identity_scoped_filesystem_all_twelve_endpoints(self) -> None:
        """Exercise all 12 /v1/filesystem/{uid}/{gid}/* endpoints and OS permission enforcement."""
        assert self.sandbox is not None
        root_base = f"/tmp/idfs-{uuid4().hex[:8]}"
        root_secret = f"{root_base}/root-only.txt"
        user_workspace = f"{root_base}/user"

        prep = await self.sandbox.commands.run(
            f"mkdir -p {user_workspace} && "
            f"chown 1000:1000 {user_workspace} && "
            f"chmod 0755 {root_base} {user_workspace} && "
            f"printf 'top-secret' > {root_secret} && "
            f"chown 0:0 {root_secret} && chmod 0600 {root_secret}"
        )
        assert prep.error is None

        fs1000 = self.sandbox.files_with_identity(1000, 1000)

        # 1. POST /v1/filesystem/{uid}/{gid}/directories
        sub_dir = f"{user_workspace}/nested"
        await fs1000.create_directories([WriteEntry(path=sub_dir, mode=755)])

        # 2. POST /v1/filesystem/{uid}/{gid}/files/upload
        file_a = f"{sub_dir}/alpha.txt"
        await fs1000.write_files(
            [WriteEntry(path=file_a, data="alpha old alpha", mode=640)]
        )

        # 3. GET /v1/filesystem/{uid}/{gid}/files/info
        info_map = await fs1000.get_file_info([file_a])
        assert file_a in info_map
        stat_owner = await self.sandbox.commands.run(
            ["stat", "-c", "%u:%g", file_a]
        )
        assert "".join(m.text for m in stat_owner.logs.stdout).strip() == "1000:1000"

        # 4. GET /v1/filesystem/{uid}/{gid}/directories/list
        listed = await fs1000.list_directory(
            DirectoryListEntry(path=user_workspace, depth=2)
        )
        assert any(entry.path == file_a for entry in listed)

        # 5. GET /v1/filesystem/{uid}/{gid}/files/search
        found = await fs1000.search(
            SearchEntry(path=user_workspace, pattern="*.txt")
        )
        assert [entry.path for entry in found] == [file_a]

        # 6. POST /v1/filesystem/{uid}/{gid}/files/replace
        replaced = await fs1000.replace_contents_detailed(
            [
                ContentReplaceEntry(
                    path=file_a, old_content="alpha", new_content="omega"
                )
            ]
        )
        assert len(replaced) == 1
        assert replaced[0].replaced_count == 2

        # 7. POST /v1/filesystem/{uid}/{gid}/files/permissions
        await fs1000.set_permissions([SetPermissionEntry(path=file_a, mode=600)])
        updated_info = await fs1000.get_file_info([file_a])
        assert updated_info[file_a].mode == 600

        # 8. POST /v1/filesystem/{uid}/{gid}/files/mv
        file_b = f"{sub_dir}/beta.txt"
        await fs1000.move_files([MoveEntry(src=file_a, dest=file_b)])

        # 9. GET /v1/filesystem/{uid}/{gid}/files/download (+ root 0600 permission rejection)
        content = await fs1000.read_file(file_b)
        assert content == "omega old omega"

        with pytest.raises(SandboxApiException) as denied_err:
            await fs1000.read_file(root_secret)
        assert denied_err.value.status_code in (403, 500)

        # 10. GET /v1/filesystem/{uid}/{gid}/files/watch
        assert isinstance(fs1000, WatchFilesystem)
        watched_file = f"{sub_dir}/watched.txt"
        async with fs1000.watch(sub_dir, recursive=False) as watch:
            init_ev = await asyncio.wait_for(watch.__anext__(), timeout=10.0)
            assert init_ev.type == "init"

            await fs1000.write_file(watched_file, "watch-payload")
            saw_change = False
            deadline = time.monotonic() + 10.0
            while time.monotonic() < deadline:
                ev = await asyncio.wait_for(
                    watch.__anext__(),
                    timeout=max(0.5, deadline - time.monotonic()),
                )
                if ev.path == watched_file and ev.type in {"create", "write"}:
                    saw_change = True
                    break
            assert saw_change, "Expected fsnotify event on identity-scoped watch"

        # 11. DELETE /v1/filesystem/{uid}/{gid}/files
        await fs1000.delete_files([file_b, watched_file])
        remaining = await fs1000.list_directory(
            DirectoryListEntry(path=sub_dir, depth=1)
        )
        assert remaining == []

        # 12. DELETE /v1/filesystem/{uid}/{gid}/directories
        await fs1000.delete_directories([sub_dir])
        after_dir_del = await fs1000.list_directory(
            DirectoryListEntry(path=user_workspace, depth=1)
        )
        assert after_dir_del == []

    @pytest.mark.order(6)
    async def test_metrics_watch_sse_stream(self) -> None:
        """Exercise GET /metrics/watch SSE stream right before class teardown."""
        assert self.sandbox is not None
        execd_ep = await self.sandbox.get_endpoint(DEFAULT_EXECD_PORT)
        headers = execd_ep.build_request_headers(self.connection_config)

        samples: list[dict[str, object]] = []
        async with httpx.AsyncClient(
            headers={**headers, "Connection": "close"},
            timeout=35.0,
            trust_env=False,
        ) as sse_client:
            async with sse_client.stream(
                "GET",
                _endpoint_url(execd_ep, "/metrics/watch"),
                headers={"Accept": "text/event-stream"},
            ) as stream:
                assert stream.status_code == 200
                async for line in stream.aiter_lines():
                    text = line.strip()
                    if not text:
                        continue
                    payload_text = (
                        text[len("data:") :].strip()
                        if text.startswith("data:")
                        else text
                    )
                    if not payload_text.startswith("{"):
                        continue
                    sample = json.loads(payload_text)
                    if "error" in sample and sample["error"]:
                        pytest.fail(f"/metrics/watch emitted error event: {sample}")
                    assert float(sample["cpu_count"]) > 0
                    assert float(sample["mem_total_mib"]) > 0
                    assert int(sample["timestamp"]) > 0
                    samples.append(sample)
                    if len(samples) >= 2:
                        break
        assert len(samples) == 2
