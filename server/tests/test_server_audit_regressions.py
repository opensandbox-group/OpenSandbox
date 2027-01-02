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

"""Focused regression tests for the server audit & hardening fixes."""

from __future__ import annotations

import logging
import socket
import threading
import time
from datetime import datetime, timedelta, timezone
from pathlib import Path
from types import SimpleNamespace
from typing import Any
from unittest.mock import AsyncMock, MagicMock

import httpx
import pytest
import websockets
from fastapi import BackgroundTasks, HTTPException
from fastapi.testclient import TestClient
from kubernetes.client import ApiException
from pydantic import ValidationError

from opensandbox_server.api import lifecycle as lifecycle_api
from opensandbox_server.api.proxy import (
    _relay_backend_messages,
    _truncate_ws_close_reason,
)
from opensandbox_server.api.schema import (
    CreateSandboxRequest,
    CreateSandboxResponse,
    CredentialProxyConfig,
    Endpoint,
    FsbTemplateReadiness,
    ImageSpec,
    ListSandboxesRequest,
    ListSnapshotsRequest,
    OSSFS,
    PaginationRequest,
    ResourceLimits,
    Sandbox,
    SandboxFilter,
    SandboxStatus,
    SnapshotFilter,
    Volume,
)
from opensandbox_server.cli import copy_example_config, render_full_config
from opensandbox_server.config import (
    AgentSandboxRuntimeConfig,
    AppConfig,
    DockerConfig,
    GATEWAY_ROUTE_MODE_URI,
    GatewayConfig,
    GatewayRouteModeConfig,
    INGRESS_MODE_GATEWAY,
    IngressConfig,
    KubernetesRuntimeConfig,
    LogConfig,
    RuntimeConfig,
    ServerConfig,
    StorageConfig,
    TenantsConfig,
    load_config,
    tomllib,
)
from opensandbox_server.extensions.codec import apply_access_renew_extend_seconds_to_mapping
from opensandbox_server.extensions.keys import (
    ACCESS_RENEW_EXTEND_SECONDS_KEY,
    ACCESS_RENEW_EXTEND_SECONDS_METADATA_KEY,
    EXTENSIONS_ANNOTATION_PREFIX,
)
from opensandbox_server.extensions.validation import validate_extensions
from opensandbox_server.integrations.idle_pause import metrics as idle_pause_metrics
from opensandbox_server.integrations.idle_pause.redis_client import (
    connect_idle_pause_redis_from_config,
    sanitize_dsn,
)
from opensandbox_server.integrations.otel import metrics as otel_metrics
from opensandbox_server.integrations.renew_intent.redis_client import (
    connect_renew_intent_redis_from_config,
)
from opensandbox_server.middleware.auth import AuthMiddleware
from opensandbox_server.middleware.request_id import sanitize_request_id
from opensandbox_server.repositories.snapshots.sqlite import SQLiteSnapshotRepository
from opensandbox_server.repositories.templates.sqlite import (
    SQLiteFastSandboxTemplateRepository,
)
from opensandbox_server.services.constants import (
    OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT,
    SandboxErrorCodes,
)
from opensandbox_server.services.docker.container_ops import DockerContainerOpsMixin
from opensandbox_server.services.docker.docker_diagnostics import _container_lifecycle_state
from opensandbox_server.services.docker.metadata import DockerMetadataStore
from opensandbox_server.services.docker.ossfs_mixin import OSSFSMixin
from opensandbox_server.services.docker.port_allocator import _port_is_free
from opensandbox_server.services.docker.volumes import _parse_bind_container_path
from opensandbox_server.services.fast_sandbox.auth import TokenSource
from opensandbox_server.services.helpers import build_list_sandboxes_response
from opensandbox_server.services.k8s.agent_sandbox_provider import AgentSandboxProvider
from opensandbox_server.services.k8s.error_helpers import _is_not_found_error
from opensandbox_server.services.k8s.image_pull_secret_helper import merge_image_pull_secrets
from opensandbox_server.services.k8s.informer import WorkloadInformer
from opensandbox_server.services.k8s.windows_profile import build_windows_profile_env
from opensandbox_server.services.lifecycle_history import (
    _provenance_snapshot,
    schedule_lifecycle_history_metadata,
)
from opensandbox_server.services.snapshot_models import (
    SnapshotRecord,
    SnapshotRestoreConfig,
    SnapshotState,
    SnapshotStatusRecord,
)
from opensandbox_server.services.snapshot_repository import SnapshotListQuery
from opensandbox_server.services.templates.template_models import (
    FastSandboxTemplateListQuery,
    FastSandboxTemplatePhase,
    FastSandboxTemplateRecord,
)
from opensandbox_server.tenants.file_provider import FileTenantProvider
from opensandbox_server.tenants.http_provider import (
    HTTPTenantProvider,
    HTTPTenantProviderConfig,
)


def test_log_config_validates_level_and_expands_tilde() -> None:
    with pytest.raises(ValidationError):
        LogConfig(level="TRACE")

    cfg = LogConfig(level="warning", file_enabled=True, file_path="~/osb-audit/server.log")
    assert cfg.level == "WARNING"
    resolved = cfg.resolved_file_path()
    assert resolved is not None
    assert not resolved.startswith("~")
    assert resolved.replace("\\", "/").endswith("osb-audit/server.log")


def test_tenants_config_validates_http_url_and_auth_pair() -> None:
    with pytest.raises(ValidationError, match="http:// or https://"):
        TenantsConfig(provider="http", endpoint="ftp://auth.internal/v1")

    with pytest.raises(ValidationError, match="auth_header and auth_token"):
        TenantsConfig(
            provider="http",
            endpoint="https://auth.internal/v1",
            auth_header="X-Internal-Token",
        )


def test_cli_copy_example_default_kind_and_full_config_valid_toml(tmp_path: Path) -> None:
    copied = copy_example_config(tmp_path / "example.toml")
    assert copied.exists()
    assert "[runtime]" in copied.read_text(encoding="utf-8")

    full_path = render_full_config(tmp_path / "full.toml")
    raw = full_path.read_text(encoding="utf-8")
    parsed = tomllib.loads(raw)
    for section in (
        "server",
        "proxy",
        "log",
        "tenants",
        "renew_intent",
        "automation",
        "otel",
        "execd",
        "secure_runtime",
    ):
        assert section in parsed


def test_request_id_sanitization_and_auth_exempt_paths() -> None:
    assert sanitize_request_id("req-123_abc.45") == "req-123_abc.45"
    injected = sanitize_request_id("bad\r\n[INFO] forged-log")
    assert injected != "bad\r\n[INFO] forged-log"
    assert len(injected) == 32
    oversized = sanitize_request_id("a" * 200)
    assert len(oversized) == 32

    assert "/docs/oauth2-redirect" in AuthMiddleware.EXEMPT_PATHS
    assert "/health-extra" not in AuthMiddleware.EXEMPT_PATHS


def test_http_tenant_provider_zero_ttl_singleflight_and_stale_cooldown() -> None:
    barrier = threading.Barrier(2)
    calls = 0

    def handler(request: httpx.Request) -> httpx.Response:
        nonlocal calls
        calls += 1
        if calls == 1:
            barrier.wait(timeout=2.0)
            return httpx.Response(200, json={"namespace": "ns-zero", "ttl": 0})
        raise httpx.ConnectError("upstream down")

    provider = HTTPTenantProvider(
        HTTPTenantProviderConfig(
            endpoint="https://tenants.internal/resolve",
            max_stale_seconds=60.0,
        )
    )
    provider._client = httpx.Client(transport=httpx.MockTransport(handler))
    provider._ready = True

    results: list[Any] = []
    errors: list[Exception] = []

    def worker_one() -> None:
        try:
            results.append(provider.lookup("key-zero"))
        except Exception as exc:  # noqa: BLE001
            errors.append(exc)

    t1 = threading.Thread(target=worker_one)
    t1.start()
    while "key-zero" not in provider._inflight:
        time.sleep(0.005)

    def worker_two() -> None:
        try:
            barrier.wait(timeout=2.0)
            results.append(provider.lookup("key-zero"))
        except Exception as exc:  # noqa: BLE001
            errors.append(exc)

    t2 = threading.Thread(target=worker_two)
    t2.start()
    t1.join(timeout=3.0)
    t2.join(timeout=3.0)

    assert not errors
    assert len(results) == 2
    assert all(r is not None and r.namespace == "ns-zero" for r in results)
    assert calls == 1

    # Stale outage cooldown avoids hammering upstream on back-to-back calls
    stale_entry = provider.lookup("key-zero")
    assert stale_entry is not None and stale_entry.namespace == "ns-zero"
    assert calls == 2
    stale_entry_again = provider.lookup("key-zero")
    assert stale_entry_again is not None and stale_entry_again.namespace == "ns-zero"
    assert calls == 2

    # Age past max_stale_seconds -> auth key evicted from _cache without leaking
    # raw API keys, while _known_tenants preserves the namespace for background
    # IdlePauseSweeper sweeps after auth-cache expiry.
    provider._cache["key-zero"].fetched_at -= 120.0
    listed_after_expiry = provider.list_tenants()
    assert "key-zero" not in provider._cache
    assert len(listed_after_expiry) == 1
    assert listed_after_expiry[0].namespace == "ns-zero"
    assert listed_after_expiry[0].api_keys == ()
    provider.close()
    assert provider.list_tenants() == []


def test_file_tenant_provider_rejects_duplicate_name_and_notifies_on_delete(
    tmp_path: Path,
) -> None:
    dup_file = tmp_path / "dup.toml"
    dup_file.write_text(
        '[[tenants]]\nname = "t1"\nnamespace = "ns1"\napi_keys = ["k1"]\n'
        '[[tenants]]\nname = "t1"\nnamespace = "ns2"\napi_keys = ["k2"]\n',
        encoding="utf-8",
    )
    bad_provider = FileTenantProvider(str(dup_file))
    with pytest.raises(ValueError, match="Duplicate tenant name"):
        bad_provider.start()

    valid_file = tmp_path / "valid.toml"
    valid_file.write_text(
        '[[tenants]]\nname = "t1"\nnamespace = " ns-a "\napi_keys = ["k1"]\n',
        encoding="utf-8",
    )
    provider = FileTenantProvider(str(valid_file))
    observed: list[list[str]] = []
    provider.on_reload(lambda entries: observed.append([e.namespace for e in entries]))
    provider._reload()
    assert observed == [["ns-a"]]

    valid_file.unlink()
    provider._reload()
    assert observed[-1] == []
    assert provider.lookup("k1") is None


def test_extensions_ascii_digits_and_annotation_length_validation() -> None:
    with pytest.raises(HTTPException) as exc_info:
        validate_extensions({ACCESS_RENEW_EXTEND_SECONDS_KEY: "٣٠٠"})
    assert exc_info.value.status_code == 400

    target: dict[str, str] = {}
    apply_access_renew_extend_seconds_to_mapping(
        target, {ACCESS_RENEW_EXTEND_SECONDS_KEY: "00300"}
    )
    assert target[ACCESS_RENEW_EXTEND_SECONDS_METADATA_KEY] == "300"

    with pytest.raises(HTTPException) as long_exc:
        validate_extensions({f"{EXTENSIONS_ANNOTATION_PREFIX}{'a' * 60}": "val"})
    assert long_exc.value.status_code == 400

    import sys
    from opensandbox_server.api.schema import SandboxLifecycle
    from opensandbox_server.extensions.validation import validate_renew_policy_conflict

    max_digits = sys.get_int_max_str_digits() if hasattr(sys, "get_int_max_str_digits") else 4300
    huge_digits = "9" * (max_digits + 500)
    with pytest.raises(HTTPException) as huge_exc:
        validate_extensions({ACCESS_RENEW_EXTEND_SECONDS_KEY: huge_digits})
    assert huge_exc.value.status_code == 400
    detail = huge_exc.value.detail
    assert isinstance(detail, dict) and detail.get("code") == SandboxErrorCodes.INVALID_PARAMETER

    # validate_renew_policy_conflict must defer over-limit digit strings cleanly without 500.
    validate_renew_policy_conflict(
        SandboxLifecycle.model_validate({"renewalPolicy": {"extendSeconds": 300}}),
        {ACCESS_RENEW_EXTEND_SECONDS_KEY: "0" * (max_digits + 500) + "300"},
    )


@pytest.mark.asyncio
async def test_proxy_ws_close_reason_truncation_and_connection_closed() -> None:
    multibyte_reason = "错误原因" * 20
    truncated = _truncate_ws_close_reason(multibyte_reason)
    assert len(truncated.encode("utf-8")) <= 123

    ws = MagicMock()
    ws.close = AsyncMock()
    backend = MagicMock()
    backend.recv = AsyncMock(side_effect=websockets.ConnectionClosedError(None, None))
    cancel_scope = MagicMock()

    await _relay_backend_messages(ws, backend, cancel_scope)
    ws.close.assert_awaited_once()
    cancel_scope.cancel.assert_called_once()


def test_lifecycle_history_empty_metadata_and_pool_provenance(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr(
        "opensandbox_server.services.lifecycle_history.lifecycle_history_enabled",
        lambda: True,
    )
    tasks = BackgroundTasks()
    now = datetime.now(timezone.utc)
    sbx = Sandbox(
        id="sbx-meta",
        status=SandboxStatus(state="Running"),
        metadata=None,
        created_at=now,
    )
    schedule_lifecycle_history_metadata(tasks, sbx)
    assert len(tasks.tasks) == 1
    assert tasks.tasks[0].kwargs["metadata"] == {}

    pool_req = CreateSandboxRequest(extensions={"poolRef": "warm-pool"})
    snap = _provenance_snapshot(pool_req, resolved_image_uri=None, artifact_refs=None)
    assert snap["provisioning_kind"] == "pool"


def test_paginate_and_filter_handles_none_created_at_with_aware_timestamps() -> None:
    now = datetime.now(timezone.utc)
    s1 = Sandbox(id="s1", status=SandboxStatus(state="Running"), created_at=now)
    s2 = Sandbox.model_construct(
        id="s2",
        status=SandboxStatus(state="Running"),
        created_at=None,
        metadata=None,
    )
    resp = build_list_sandboxes_response(
        [s2, s1],
        ListSandboxesRequest(
            filter=SandboxFilter(),
            pagination=PaginationRequest(page=1, page_size=10),
        ),
    )
    assert [item.id for item in resp.items] == ["s1", "s2"]
    assert resp.pagination.total_items == 2


def test_docker_container_ops_env_validation_and_mitm_masking() -> None:
    class _OpsHost(DockerContainerOpsMixin):
        def __init__(self) -> None:
            self.app_config = AppConfig(
                runtime=RuntimeConfig(type="docker", execd_image="execd:dev", execd_run_as_init=True),
                docker=DockerConfig(),
            )

        def _inspect_image_config(self, image_uri: str, sandbox_id: str) -> dict[str, Any]:
            return {
                "Env": [f"{OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT}=true"],
            }

    host = _OpsHost()
    bad_req = CreateSandboxRequest(
        image=ImageSpec(uri="python:3.11"),
        entrypoint=["python"],
        resource_limits=ResourceLimits({"cpu": "1"}),
        env={"EXECD_INIT_AUTH=1": "bypass"},
    )
    with pytest.raises(HTTPException) as exc_info:
        host._build_labels_and_env("sbx-1", bad_req, None)
    assert exc_info.value.status_code == 400

    ok_req = CreateSandboxRequest(
        image=ImageSpec(uri="python:3.11"),
        entrypoint=["python"],
        resource_limits=ResourceLimits({"cpu": "1"}),
        env={"OPENSANDBOX_ID": "spoofed", "EXECD_INIT": "0", "USER_KEY": "ok"},
    )
    _, env_list = host._build_labels_and_env("sbx-real", ok_req, None)
    assert env_list.count("OPENSANDBOX_ID=sbx-real") == 1
    assert not any(e.startswith("OPENSANDBOX_ID=spoofed") for e in env_list)
    assert env_list.count("EXECD_INIT=1") == 1

    masked = host._mask_inherited_system_env(
        {"Env": [f"{OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT}=true"]},
        env_list,
    )
    assert f"{OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT}=false" in masked


def test_ossfs_credential_validation_fingerprint_conflict_and_failed_unmount(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    class _OSSHost(OSSFSMixin):
        def __init__(self, mount_root: str) -> None:
            self.app_config = AppConfig(
                runtime=RuntimeConfig(type="docker", execd_image="execd:dev"),
                storage=StorageConfig(ossfs_mount_root=mount_root),
            )
            self._ossfs_mount_lock = threading.Lock()
            self._ossfs_mount_ref_counts: dict[str, int] = {}
            self._ossfs_mount_fingerprints: dict[str, str] = {}
            self._ossfs_path_locks: dict[str, threading.Lock] = {}
            self.mounted_calls = 0

        def _mount_ossfs_backend_path(self, volume: Volume, backend_path: str) -> None:
            self.mounted_calls += 1

        @staticmethod
        def _unmount_ossfs_path(mount_key: str) -> None:
            raise HTTPException(
                status_code=500,
                detail={"code": SandboxErrorCodes.OSSFS_UNMOUNT_FAILED, "message": "busy"},
            )

    host = _OSSHost(str(tmp_path))
    with pytest.raises(HTTPException) as cred_exc:
        host._validate_ossfs_credentials("ak:injected", "sk", "1.0")
    assert cred_exc.value.status_code == 400

    vol_a = Volume(
        name="oss",
        mount_path="/mnt/oss",
        ossfs=OSSFS(
            bucket="my-bucket",
            endpoint="oss-cn-hangzhou.aliyuncs.com",
            access_key_id="ak-1",
            access_key_secret="sk-1",
        ),
    )
    vol_b = Volume(
        name="oss",
        mount_path="/mnt/oss",
        ossfs=OSSFS(
            bucket="my-bucket",
            endpoint="oss-cn-hangzhou.aliyuncs.com",
            access_key_id="ak-2",
            access_key_secret="sk-2",
        ),
    )
    mount_key = host._ensure_ossfs_mounted(vol_a)
    assert host._ossfs_mount_ref_counts[mount_key] == 1

    with pytest.raises(HTTPException) as conflict_exc:
        host._ensure_ossfs_mounted(vol_b)
    assert conflict_exc.value.status_code == 409

    # Failed unmount must keep the reference count intact for retry
    monkeypatch.setattr("opensandbox_server.services.docker.ossfs_mixin.os.path.ismount", lambda _p: True)
    with pytest.raises(HTTPException):
        host._release_ossfs_mount(mount_key)
    assert host._ossfs_mount_ref_counts[mount_key] == 1


def test_port_allocator_metadata_store_diagnostics_and_windows_bind(tmp_path: Path) -> None:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as tcp_sock:
        tcp_sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        tcp_sock.bind(("127.0.0.1", 0))
        tcp_sock.listen(1)
        bound_tcp_port = tcp_sock.getsockname()[1]
        assert not _port_is_free(bound_tcp_port, "127.0.0.1", socket.SOCK_STREAM)

    with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as udp_sock:
        udp_sock.bind(("127.0.0.1", 0))
        bound_udp_port = udp_sock.getsockname()[1]
        assert not _port_is_free(bound_udp_port, "127.0.0.1", socket.SOCK_DGRAM)

    store = DockerMetadataStore(root=tmp_path)
    with pytest.raises(ValueError, match="Invalid sandbox_id"):
        store.get("../escape", {})

    (tmp_path / "sbx-corrupt.json").write_text("[]", encoding="utf-8")
    assert store.get("sbx-corrupt", {"team": "infra"}) == {"team": "infra"}

    fake_container = SimpleNamespace(
        attrs={"State": {"Running": True, "Restarting": True, "Paused": False}}
    )
    state, reason, _ = _container_lifecycle_state(fake_container)
    assert (state, reason) == ("Running", "CONTAINER_RESTARTING")

    assert _parse_bind_container_path(r"C:\Users\demo:/workspace:ro") == "/workspace"


def test_k8s_error_helpers_informer_windows_env_and_agent_sandbox() -> None:
    assert not _is_not_found_error(ApiException(status=500, reason="etcd key not found"))
    assert _is_not_found_error(ApiException(status=404, reason=""))

    informer = WorkloadInformer(
        list_fn=lambda **_kw: {"metadata": {"resourceVersion": "1"}, "items": []},
        enable_watch=False,
        thread_name="batchsandboxes/default",
    )
    assert informer._full_resync() is True
    informer.track_write({"metadata": {"name": "sbx-1", "resourceVersion": "10"}})
    assert informer.list_if_synced() is None

    # The write stays pending until its own watch event, which comes before the DELETED one
    for event_type, version in (("MODIFIED", "10"), ("DELETED", "11")):
        informer._handle_event(
            {
                "type": event_type,
                "object": {"metadata": {"name": "sbx-1", "resourceVersion": version}},
            }
        )
    assert informer.list_if_synced() == []

    win_env = build_windows_profile_env({"FOO": "bar", "UNSET": None}, {})
    env_names = {item["name"]: item["value"] for item in win_env}
    assert env_names["FOO"] == "bar"
    assert "UNSET" not in env_names

    merged_secrets = merge_image_pull_secrets([{"name": "base-pull"}], "per-sbx-pull")
    assert merged_secrets == [
        {"name": "base-pull"},
        {"name": "per-sbx-pull"},
    ]

    mock_k8s = MagicMock()
    provider = AgentSandboxProvider(mock_k8s)
    terminating_workload = {
        "metadata": {
            "name": "sbx-agent",
            "deletionTimestamp": "2026-04-01T00:00:00Z",
        },
        "status": {
            "conditions": [{"type": "Ready", "status": "True"}],
            "podIPs": ["10.244.0.9"],
        },
    }
    assert provider.get_status(terminating_workload)["state"] == "Stopping"
    ep = provider.get_endpoint_info(terminating_workload, 8080, "sbx-agent")
    assert ep is not None and ep.endpoint == "10.244.0.9:8080"
    mock_k8s.list_pods.assert_not_called()


def test_sqlite_repositories_utc_ordering_and_clean_close(tmp_path: Path) -> None:
    snap_repo = SQLiteSnapshotRepository(str(tmp_path / "snapshots.db"))
    # t_later is 02:00 UTC (10:00+08:00), t_earlier is 01:30 UTC (01:30Z).
    # Without UTC normalization, "10:00" > "01:30" or mixed offsets sort wrong!
    t_earlier = datetime(2026, 5, 1, 9, 30, tzinfo=timezone(timedelta(hours=8)))  # 01:30 UTC
    t_later = datetime(2026, 5, 1, 2, 0, tzinfo=timezone.utc)  # 02:00 UTC

    for sid, ts in (("snap-early", t_earlier), ("snap-late", t_later)):
        snap_repo.create(
            SnapshotRecord(
                id=sid,
                source_sandbox_id="sbx-1",
                namespace="default",
                name=sid,
                description=None,
                restore_config=SnapshotRestoreConfig(image="img:1"),
                status=SnapshotStatusRecord(state=SnapshotState.READY, last_transition_at=ts),
                created_at=ts,
                updated_at=ts,
            )
        )
    listed = snap_repo.list(SnapshotListQuery(page=1, page_size=10))
    assert [item.id for item in listed.items] == ["snap-late", "snap-early"]
    snap_repo.close()

    tpl_repo = SQLiteFastSandboxTemplateRepository(str(tmp_path / "templates.db"))
    for tid, ts in (("tpl-early", t_earlier), ("tpl-late", t_later)):
        tpl_repo.create(
            FastSandboxTemplateRecord(
                template_id=tid,
                namespace="default",
                crd_name=tid,
                spec={"image": "python:3.11"},
                metadata={},
                phase=FastSandboxTemplatePhase.PENDING,
                created_at=ts,
                updated_at=ts,
            )
        )
    tpl_listed = tpl_repo.list(FastSandboxTemplateListQuery(namespace="default"))
    assert [item.template_id for item in tpl_listed.items] == ["tpl-late", "tpl-early"]
    tpl_repo.close()


def test_fsb_token_source_singleflight_waiter_fails_fast() -> None:
    mint_started = threading.Event()
    release_mint = threading.Event()
    mint_calls = 0

    class _CoreV1:
        def __init__(self) -> None:
            self.api_client = SimpleNamespace(
                configuration=SimpleNamespace(
                    verify_ssl=True,
                    host="https://127.0.0.1:6443",
                )
            )

        def create_namespaced_service_account_token(self, *_a: Any, **_kw: Any) -> Any:
            nonlocal mint_calls
            mint_calls += 1
            mint_started.set()
            release_mint.wait(timeout=2.0)
            raise RuntimeError("apiserver unavailable")

    source = TokenSource(lambda: _CoreV1(), "ns-a", "sa-a")
    source._backoff = 0  # Even if backoff expires before waiter wakes, waiter must not re-mint

    errors: list[Exception] = []
    t2_entered = threading.Event()

    def first_caller() -> None:
        try:
            source.token()
        except Exception as exc:  # noqa: BLE001
            errors.append(exc)

    t1 = threading.Thread(target=first_caller)
    t1.start()
    assert mint_started.wait(timeout=2.0)

    def second_caller() -> None:
        try:
            t2_entered.set()
            source.token()
        except Exception as exc:  # noqa: BLE001
            errors.append(exc)

    t2 = threading.Thread(target=second_caller)
    t2.start()
    assert t2_entered.wait(timeout=2.0)
    time.sleep(0.02)  # allow t2 to block on flight.done.wait()
    release_mint.set()
    t1.join(timeout=3.0)
    t2.join(timeout=3.0)

    assert len(errors) == 2
    assert mint_calls == 1


@pytest.mark.asyncio
async def test_redis_dsn_sanitization_close_on_failed_ping_and_otel_rebind(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    assert sanitize_dsn("unix:///var/run/redis.sock") == "unix:///var/run/redis.sock"
    assert sanitize_dsn("redis://:s3cr3t@[2001:db8::1]:6379/2") == "redis://[2001:db8::1]:6379/2"
    assert sanitize_dsn("not-a-dsn") == "<unparsable-redis-dsn>"
    assert sanitize_dsn("redis:///0") == "<unparsable-redis-dsn>"

    fake_client = MagicMock()
    fake_client.ping = AsyncMock(side_effect=OSError("connection refused"))
    fake_client.aclose = AsyncMock()
    monkeypatch.setattr(
        "opensandbox_server.integrations.idle_pause.redis_client.redis_async.from_url",
        lambda *_a, **_kw: fake_client,
    )
    monkeypatch.setattr(
        "opensandbox_server.integrations.renew_intent.redis_client.redis_async.from_url",
        lambda *_a, **_kw: fake_client,
    )

    cfg = AppConfig.model_validate(
        {
            "runtime": {"type": "kubernetes", "execd_image": "execd:dev"},
            "automation": {
                "idle_pause": {
                    "enabled": True,
                    "redis": {"dsn": "redis://localhost:6379/0"},
                }
            },
            "renew_intent": {
                "enabled": True,
                "redis": {"enabled": True, "dsn": "redis://localhost:6379/0"},
            },
        }
    )
    with pytest.raises(OSError):
        await connect_idle_pause_redis_from_config(cfg)
    assert fake_client.aclose.await_count == 1

    with pytest.raises(OSError):
        await connect_renew_intent_redis_from_config(cfg)
    assert fake_client.aclose.await_count == 2

    from opentelemetry.sdk.metrics import MeterProvider
    from opentelemetry.sdk.metrics.export import InMemoryMetricReader

    # Pre-warm idle_pause instruments while OTel metrics are disabled (NoOp),
    # then bind an active server MeterProvider and verify reset_instruments() rebinds them.
    otel_metrics.shutdown_otel_metrics()
    idle_pause_metrics.record_pause_request(outcome="gated")

    reader = InMemoryMetricReader()
    provider = MeterProvider(metric_readers=[reader])
    otel_metrics._meter_provider = provider
    idle_pause_metrics.reset_instruments()
    try:
        idle_pause_metrics.record_pause_request(outcome="accepted")
        data = reader.get_metrics_data()
        assert data is not None
        metric_names = {
            metric.name
            for rm in data.resource_metrics
            for sm in rm.scope_metrics
            for metric in sm.metrics
        }
        assert idle_pause_metrics.PAUSE_REQUESTS_COUNTER in metric_names
    finally:
        otel_metrics.shutdown_otel_metrics()


def test_template_id_allows_credential_proxy_extra_forbid_and_create_location_header(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    req = CreateSandboxRequest.model_validate(
        {
            "templateId": "tpl-00000000-0000-0000-0000-000000000001",
            "timeout": 300,
            "credentialProxy": {"enabled": True},
        }
    )
    assert req.template_id == "tpl-00000000-0000-0000-0000-000000000001"
    assert req.credential_proxy == CredentialProxyConfig(enabled=True)

    secure_req = CreateSandboxRequest.model_validate(
        {
            "templateId": "tpl-00000000-0000-0000-0000-000000000001",
            "timeout": 300,
            "secureAccess": True,
        }
    )
    assert secure_req.secure_access is True

    for model_cls, bad_payload in (
        (FsbTemplateReadiness, {"probe": "tcp://127.0.0.1:44772", "unexpected": 1}),
        (SnapshotFilter, {"name": "snap", "unexpected": 1}),
        (SandboxFilter, {"state": ["Running"], "unexpected": 1}),
        (PaginationRequest, {"page": 1, "unexpected": 1}),
        (ListSandboxesRequest, {"unexpected": 1}),
        (ListSnapshotsRequest, {"unexpected": 1}),
    ):
        with pytest.raises(ValidationError):
            model_cls.model_validate(bad_payload)

    from opensandbox_server import main as server_main

    now = datetime(2026, 6, 1, tzinfo=timezone.utc)
    fake_service = MagicMock()
    fake_service.create_sandbox = AsyncMock(
        return_value=CreateSandboxResponse(
            id="sbx-loc-123",
            status=SandboxStatus(state="Running"),
            created_at=now,
            expires_at=now + timedelta(minutes=5),
            entrypoint=["python"],
        )
    )
    monkeypatch.setattr(lifecycle_api, "sandbox_service", fake_service)
    monkeypatch.setattr(lifecycle_api, "schedule_lifecycle_history_create", lambda *_a, **_kw: None)

    headers: dict[str, str] = {}
    if server_main.app_config.server.api_key:
        headers["OPEN-SANDBOX-API-KEY"] = server_main.app_config.server.api_key

    client = TestClient(server_main.app)
    resp = client.post(
        "/v1/sandboxes",
        headers=headers,
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python"],
            "timeout": 300,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
        },
    )
    assert resp.status_code == 202
    assert resp.headers.get("Location") == "/v1/sandboxes/sbx-loc-123"


def test_internal_proxy_normalizes_sidecar_text_errors_to_json_except_501(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    from opensandbox_server import main as server_main
    from opensandbox_server.api import credential_vault as credential_vault_api
    from opensandbox_server.api import network_policy as network_policy_api

    non_forward_cfg = AppConfig(
        runtime=RuntimeConfig(type="docker", execd_image="execd:dev"),
    )
    monkeypatch.setattr(network_policy_api, "get_config", lambda: non_forward_cfg)
    monkeypatch.setattr(credential_vault_api, "get_config", lambda: non_forward_cfg)

    fake_service = MagicMock()
    fake_service.get_endpoint.return_value = Endpoint(
        endpoint="10.244.0.15:18080",
        headers={"OPENSANDBOX-EGRESS-AUTH": "tok-1"},
    )
    monkeypatch.setattr(lifecycle_api, "sandbox_service", fake_service)

    def make_client(status_code: int, content_type: str, body: bytes) -> httpx.AsyncClient:
        def handler(_req: httpx.Request) -> httpx.Response:
            return httpx.Response(
                status_code=status_code,
                headers={"content-type": content_type},
                stream=httpx.ByteStream(body),
            )

        return httpx.AsyncClient(transport=httpx.MockTransport(handler))

    headers: dict[str, str] = {}
    if server_main.app_config.server.api_key:
        headers["OPEN-SANDBOX-API-KEY"] = server_main.app_config.server.api_key

    prev_http_client = getattr(server_main.app.state, "http_client", None)
    client = TestClient(server_main.app)
    try:
        server_main.app.state.http_client = make_client(
            409, "text/plain; charset=utf-8", b"vault already exists\n"
        )
        r409 = client.post(
            "/v1/sandboxes/sbx-1/credential-vault",
            headers=headers,
            json={"credentials": [], "bindings": []},
        )
        assert r409.status_code == 409
        assert r409.headers["content-type"].startswith("application/json")
        assert r409.json() == {"code": "CONFLICT", "message": "vault already exists"}

        server_main.app.state.http_client = make_client(
            400, "text/plain; charset=utf-8", b"invalid policy rule\n"
        )
        r400 = client.patch(
            "/v1/sandboxes/sbx-1/networkpolicy",
            headers=headers,
            json=[{"action": "deny", "target": "example.com"}],
        )
        assert r400.status_code == 400
        assert r400.headers["content-type"].startswith("application/json")
        assert r400.json() == {
            "code": SandboxErrorCodes.INVALID_PARAMETER,
            "message": "invalid policy rule",
        }

        # 501 for dropEstablished=true is explicitly documented as text/plain in OpenAPI.
        server_main.app.state.http_client = make_client(
            501, "text/plain; charset=utf-8", b"conntrack flush unsupported"
        )
        r501 = client.patch(
            "/v1/sandboxes/sbx-1/networkpolicy?dropEstablished=true",
            headers=headers,
            json=[{"action": "deny", "target": "example.com"}],
        )
        assert r501.status_code == 501
        assert r501.headers["content-type"].startswith("text/plain")
        assert r501.text == "conntrack flush unsupported"
    finally:
        server_main.app.state.http_client = prev_http_client


def _capture_server_warnings() -> tuple[logging.Logger, logging.Handler, list[logging.LogRecord]]:
    records: list[logging.LogRecord] = []

    class _RecordHandler(logging.Handler):
        def emit(self, record: logging.LogRecord) -> None:
            records.append(record)

    srv_logger = logging.getLogger("opensandbox_server")
    handler = _RecordHandler(level=logging.WARNING)
    srv_logger.addHandler(handler)
    return srv_logger, handler, records


def test_agent_sandbox_provider_restart_policy_pull_policy_and_ingress_enabled(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    from opensandbox_server.services.k8s.kubernetes_service import KubernetesSandboxService

    mock_k8s = MagicMock()
    default_cfg = AppConfig(
        runtime=RuntimeConfig(type="kubernetes", execd_image="execd:dev"),
        kubernetes=KubernetesRuntimeConfig(
            workload_provider="agent-sandbox",
            image_pull_policy="Always",
        ),
    )
    provider = AgentSandboxProvider(mock_k8s, default_cfg)
    pod_spec = provider._build_pod_spec(
        image_spec=ImageSpec(uri="python:3.11"),
        entrypoint=["python"],
        env={},
        resource_limits={"cpu": "500m", "memory": "512Mi"},
        execd_image="execd:dev",
        sandbox_id="sbx-1",
    )
    assert pod_spec["restartPolicy"] == "Never"
    assert pod_spec["containers"][0]["imagePullPolicy"] == "Always"

    tpl_file = tmp_path / "agent-template.yaml"
    tpl_file.write_text(
        "apiVersion: agents.x-k8s.io/v1beta1\n"
        "kind: Sandbox\n"
        "spec:\n"
        "  podTemplate:\n"
        "    spec:\n"
        "      restartPolicy: Always\n",
        encoding="utf-8",
    )
    override_cfg = AppConfig(
        runtime=RuntimeConfig(type="kubernetes", execd_image="execd:dev"),
        kubernetes=KubernetesRuntimeConfig(workload_provider="agent-sandbox"),
        agent_sandbox=AgentSandboxRuntimeConfig(
            template_file=str(tpl_file),
            ingress_enabled=False,
        ),
        ingress=IngressConfig(
            mode=INGRESS_MODE_GATEWAY,
            gateway=GatewayConfig(
                address="gateway.opensandbox.io",
                route=GatewayRouteModeConfig(mode=GATEWAY_ROUTE_MODE_URI),
            ),
        ),
    )
    srv_logger, handler, records = _capture_server_warnings()
    try:
        override_provider = AgentSandboxProvider(mock_k8s, override_cfg)
    finally:
        srv_logger.removeHandler(handler)
    assert any("restartPolicy=Always" in rec.getMessage() for rec in records)

    override_pod_spec = override_provider._build_pod_spec(
        image_spec=ImageSpec(uri="python:3.11"),
        entrypoint=["python"],
        env={},
        resource_limits={"cpu": "500m", "memory": "512Mi"},
        execd_image="execd:dev",
        sandbox_id="sbx-2",
    )
    assert override_pod_spec["restartPolicy"] == "Always"

    workload = {"status": {"podIPs": ["10.244.0.42"]}}
    ep = override_provider.get_endpoint_info(workload, 8080, "sbx-2")
    assert ep is not None and ep.endpoint == "10.244.0.42:8080"

    monkeypatch.setattr(
        "opensandbox_server.services.k8s.kubernetes_service.K8sClient",
        lambda *_a, **_kw: mock_k8s,
    )
    svc = KubernetesSandboxService(override_cfg)
    with pytest.raises(HTTPException) as exc_info:
        svc._ensure_secure_access_support(
            CreateSandboxRequest(
                image=ImageSpec(uri="python:3.11"),
                entrypoint=["python"],
                timeout=300,
                resource_limits=ResourceLimits(root={"cpu": "500m", "memory": "512Mi"}),
                secure_access=True,
            )
        )
    assert exc_info.value.status_code == 400
    with pytest.raises(HTTPException) as sign_exc:
        svc._get_secure_access_config()
    assert sign_exc.value.status_code == 400


def test_config_unknown_toml_warning_secret_repr_cors_and_idle_pause_namespaces(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    import opensandbox_server.config as config_mod
    from opensandbox_server import main as server_main
    from opensandbox_server.tenants.models import TenantEntry

    cfg_file = tmp_path / "config.toml"
    cfg_file.write_text(
        '[server]\n'
        'api_key = "super-secret-api-key"\n'
        'unknown_server_option = true\n'
        '\n'
        '[runtime]\n'
        'type = "docker"\n'
        'execd_image = "execd:dev"\n'
        '\n'
        '[docker.sandbox_env]\n'
        'CUSTOM_USER_ENV = "allowed"\n'
        '\n'
        '[renew_intent]\n'
        'enabled = true\n'
        'redis.enabled = true\n'
        'redis.dsn = "redis://:super-secret-renew@127.0.0.1:6379/0"\n'
        '\n'
        '[automation.idle_pause]\n'
        'enabled = true\n'
        'redis.dsn = "redis://:super-secret-idle@127.0.0.1:6379/1"\n'
        '\n'
        '[pause]\n'
        'legacy = true\n',
        encoding="utf-8",
    )

    prev_cfg = config_mod._config
    prev_path = config_mod._config_path
    srv_logger, handler, records = _capture_server_warnings()
    try:
        loaded = load_config(cfg_file)
        load_config(cfg_file)  # duplicate call must be deduplicated
        unknown_warnings = [
            rec.getMessage()
            for rec in records
            if "Ignoring unknown configuration key(s)" in rec.getMessage()
        ]
        assert len(unknown_warnings) == 1
        assert "pause" in unknown_warnings[0]
        assert "server.unknown_server_option" in unknown_warnings[0]
        assert "CUSTOM_USER_ENV" not in unknown_warnings[0]

        rendered_repr = repr(loaded)
        assert "super-secret-api-key" not in rendered_repr
        assert "super-secret-renew" not in rendered_repr
        assert "super-secret-idle" not in rendered_repr
        assert loaded.renew_intent.redis.dsn == "redis://:super-secret-renew@127.0.0.1:6379/0"
        assert loaded.automation.idle_pause.redis.dsn == "redis://:super-secret-idle@127.0.0.1:6379/1"
    finally:
        srv_logger.removeHandler(handler)
        config_mod._config = prev_cfg
        config_mod._config_path = prev_path

    with pytest.raises(ValidationError, match="cors_allow_credentials"):
        ServerConfig(cors_allow_origins=["*"], cors_allow_credentials=True)
    cors_ok = ServerConfig(
        cors_allow_origins=["https://console.opensandbox.io"],
        cors_allow_credentials=True,
    )
    assert cors_ok.cors_allow_credentials is True

    fake_tenant_provider = MagicMock()
    fake_tenant_provider.list_tenants.return_value = [
        TenantEntry(name="t-a", namespace="ns-alpha", api_keys=("k1",)),
        TenantEntry(name="t-b", namespace="ns-beta", api_keys=("k2",)),
    ]

    k8s_unset_ns = AppConfig(
        runtime=RuntimeConfig(type="kubernetes", execd_image="execd:dev"),
        kubernetes=KubernetesRuntimeConfig(namespace=None),
    )
    monkeypatch.setattr(server_main, "app_config", k8s_unset_ns)
    monkeypatch.setattr(server_main, "tenant_provider", None)
    assert server_main._idle_pause_namespaces() == ["default"]

    monkeypatch.setattr(server_main, "tenant_provider", fake_tenant_provider)
    assert server_main._idle_pause_namespaces() == ["ns-alpha", "ns-beta"]

    k8s_explicit_ns = AppConfig(
        runtime=RuntimeConfig(type="kubernetes", execd_image="execd:dev"),
        kubernetes=KubernetesRuntimeConfig(namespace="shared-fast"),
    )
    monkeypatch.setattr(server_main, "app_config", k8s_explicit_ns)
    assert server_main._idle_pause_namespaces() == ["shared-fast", "ns-alpha", "ns-beta"]


@pytest.mark.asyncio
async def test_helm_pods_patch_rbac_socks_env_isolation_secret_repr_and_caller_sa(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    import base64
    import yaml

    from opensandbox_server import main as server_main
    from opensandbox_server.config import SecureAccessConfig, SecureAccessKey
    from opensandbox_server.integrations.idle_pause.probe import ActivityProber
    from opensandbox_server.services.fast_sandbox.auth import (
        CALLER_SA_ENV_VAR,
        DEFAULT_SERVER_CALLER_SA,
    )

    # F-1: Helm chart workload rules must retain "patch" on "pods" for metadata_sync_pods=true.
    helpers_tpl = (
        Path(__file__).resolve().parents[2]
        / "manifests"
        / "charts"
        / "server"
        / "templates"
        / "_helpers.tpl"
    ).read_text(encoding="utf-8")
    _, after_def = helpers_tpl.split('{{- define "opensandbox-server.rbac.workloadRules" }}\n', 1)
    # The pods rule must be unconditional, before any optional provider rules.
    rules_yaml, _ = after_def.split("\n{{-", 1)
    parsed_rules = yaml.safe_load(rules_yaml)
    pods_rule = next(
        rule for rule in parsed_rules if rule.get("apiGroups") == [""] and rule.get("resources") == ["pods"]
    )
    assert set(pods_rule["verbs"]) == {"get", "list", "patch"}

    # F-2: Internal reverse-proxy and idle-pause prober must ignore ALL_PROXY=socks5://...
    monkeypatch.setenv("ALL_PROXY", "socks5://127.0.0.1:1080")
    monkeypatch.setenv("HTTP_PROXY", "http://127.0.0.1:9")
    monkeypatch.setenv("HTTPS_PROXY", "http://127.0.0.1:9")

    prober = ActivityProber(endpoint_builder=lambda _ns, _id, _port: Endpoint(endpoint="127.0.0.1:8080"))
    try:
        assert prober._client._trust_env is False
    finally:
        await prober._client.aclose()

    monkeypatch.setattr(server_main, "api_key_confirm", lambda **_kw: None)
    monkeypatch.setattr(server_main, "tenant_provider", None)
    monkeypatch.setattr(server_main, "setup_otel_metrics", lambda *_a, **_kw: None)
    monkeypatch.setattr(server_main, "setup_otel_tracing", lambda *_a, **_kw: None)
    monkeypatch.setattr(server_main, "shutdown_otel_metrics", lambda *_a, **_kw: None)
    monkeypatch.setattr(server_main, "shutdown_otel_tracing", lambda *_a, **_kw: None)
    monkeypatch.setattr(server_main, "require_extension_service", lambda *_a, **_kw: MagicMock())
    monkeypatch.setattr(
        server_main,
        "start_renew_intent_consumer",
        AsyncMock(return_value=None),
    )

    prev_http_client = getattr(server_main.app.state, "http_client", None)
    try:
        async with server_main.lifespan(server_main.app):
            assert server_main.app.state.http_client._trust_env is False
    finally:
        server_main.app.state.http_client = prev_http_client

    # S-1: SecureAccessKey.key and TenantsConfig.auth_token must not leak in repr(AppConfig).
    secret_b64 = base64.b64encode(b"super-secret-signing-key-bytes!!").decode("ascii")
    sec_cfg = AppConfig(
        runtime=RuntimeConfig(type="kubernetes", execd_image="execd:dev"),
        tenants=TenantsConfig(
            provider="http",
            endpoint="https://tenants.internal/v1",
            auth_header="Authorization",
            auth_token="Bearer top-secret-tenant-token",
        ),
        ingress=IngressConfig(
            mode=INGRESS_MODE_GATEWAY,
            gateway=GatewayConfig(
                address="gateway.opensandbox.io",
                route=GatewayRouteModeConfig(mode=GATEWAY_ROUTE_MODE_URI),
            ),
            secure_access=SecureAccessConfig(
                active_key="a",
                keys=[SecureAccessKey(key_id="a", key=secret_b64)],
            ),
        ),
    )
    sec_repr = repr(sec_cfg)
    assert secret_b64 not in sec_repr
    assert "top-secret-tenant-token" not in sec_repr

    # S-1: TokenSource caller ServiceAccount resolution order (explicit > env > default).
    monkeypatch.delenv(CALLER_SA_ENV_VAR, raising=False)
    assert TokenSource(MagicMock(), "ns-a")._service_account == DEFAULT_SERVER_CALLER_SA

    monkeypatch.setenv(CALLER_SA_ENV_VAR, "custom-release-sa")
    assert TokenSource(MagicMock(), "ns-a")._service_account == "custom-release-sa"
    assert TokenSource(MagicMock(), "ns-a", "explicit-sa")._service_account == "explicit-sa"
    with pytest.raises(ValueError, match="ServiceAccount"):
        TokenSource(MagicMock(), "ns-a", "   ")

    # HTTPTenantProvider retains SOCKS proxy support via httpx[socks], and
    # IdlePauseSweeper keeps sweeping observed tenant namespaces after auth-cache expiry.
    from opensandbox_server.integrations.idle_pause.sweeper import IdlePauseSweeper

    http_tenant_provider = HTTPTenantProvider(
        HTTPTenantProviderConfig(
            endpoint="https://tenants.internal/v1/lookup",
            max_stale_seconds=5.0,
            timeout_seconds=1.0,
        )
    )
    http_tenant_provider.start()  # ALL_PROXY=socks5://127.0.0.1:1080 is active here
    try:
        mock_resp = MagicMock()
        mock_resp.status_code = 200
        mock_resp.json.return_value = {"namespace": "ns-idle-tenant", "ttl": 1}
        mock_resp.raise_for_status = MagicMock()
        assert http_tenant_provider._client is not None
        http_tenant_provider._client.get = MagicMock(return_value=mock_resp)

        resolved = http_tenant_provider.lookup("tenant-secret-key")
        assert resolved is not None and resolved.namespace == "ns-idle-tenant"

        # Expire the per-key auth cache beyond ttl + max_stale_seconds.
        http_tenant_provider._cache["tenant-secret-key"].fetched_at -= 60.0

        k8s_multi_cfg = AppConfig(
            runtime=RuntimeConfig(type="kubernetes", execd_image="execd:dev"),
            kubernetes=KubernetesRuntimeConfig(namespace=None),
        )
        monkeypatch.setattr(server_main, "app_config", k8s_multi_cfg)
        monkeypatch.setattr(server_main, "tenant_provider", http_tenant_provider)

        swept_namespaces: list[str] = []
        fake_inventory = MagicMock()
        fake_inventory.snapshot.side_effect = (
            lambda ns: swept_namespaces.append(ns) or []
        )
        sweeper = IdlePauseSweeper(
            namespace_resolver=server_main._idle_pause_namespaces,
            inventory=fake_inventory,
            activity=MagicMock(ping=AsyncMock(return_value=None)),
            locks=MagicMock(),
            executor=MagicMock(),
        )
        await sweeper.sweep_once()
        assert swept_namespaces == ["ns-idle-tenant"]
        assert "tenant-secret-key" not in http_tenant_provider._cache
    finally:
        http_tenant_provider.close()
