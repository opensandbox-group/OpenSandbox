# pyright: reportAttributeAccessIssue=false
# protobuf-generated modules expose dynamic attributes.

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

import json
import sqlite3
from collections.abc import Iterator
from contextlib import closing
from copy import deepcopy
from dataclasses import asdict
from datetime import datetime, timezone
from pathlib import Path
from typing import Literal, cast
from unittest.mock import Mock

import pytest
from fastapi import HTTPException

from opensandbox_server.api.schema import (
    CreateSandboxRequest,
    CreateSandboxResponse,
    CreateSnapshotRequest,
)
from opensandbox_server.config import AppConfig, KubernetesRuntimeConfig, RuntimeConfig
from opensandbox_server.repositories.snapshots.sqlite import SQLiteSnapshotRepository
from opensandbox_server.services.fast_sandbox.create_mapping import (
    SOURCE_SNAPSHOT_ANNOTATION,
    map_template_create_request,
)
from opensandbox_server.services.fast_sandbox.fastpath_client import (
    FastPathClient,
    FastPathConflict,
    FastPathError,
    FastPathFailedPrecondition,
    FastPathInvalidArgument,
    FastPathNotFound,
)
from opensandbox_server.services.fast_sandbox.generated import fastpath_pb2 as pb2
from opensandbox_server.services.fast_sandbox.service import FastSandboxService
from opensandbox_server.services.fast_sandbox.snapshot_runtime import (
    PLURAL,
    SNAPSHOT_CR_TTL_SECONDS_AFTER_FINISHED,
    SNAPSHOT_ID_LABEL_KEY,
    SNAPSHOT_ID_METADATA_KEY,
    FastSandboxSnapshotRuntime,
    snapshot_id_from_crd,
)
from opensandbox_server.services.k8s.client import K8sClient
from opensandbox_server.services.k8s.snapshot_runtime import build_public_snapshot_name
from opensandbox_server.services.snapshot_models import (
    SnapshotRecord,
    SnapshotRestoreConfig,
    SnapshotState,
    SnapshotStatusRecord,
)
from opensandbox_server.services.snapshot_repository import SnapshotListQuery
from opensandbox_server.services.snapshot_restore import (
    resolve_sandbox_image_from_request,
    snapshot_restore_inflight,
)
from opensandbox_server.services.snapshot_runtime import (
    SNAPSHOT_CREATE_CONFLICT_REASON,
    SNAPSHOT_PUBLISHING_REASON,
    SnapshotRuntimePreflightError,
    SnapshotRuntimeStatus,
)
from opensandbox_server.services.snapshot_service import PersistedSnapshotService

SNAPSHOT_ID = "11111111-2222-4333-8444-555555555555"
SANDBOX_ID = "fsb-aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
SANDBOX_UID = f"uid-{SANDBOX_ID}"


class FakeFastPathClient:
    def __init__(self) -> None:
        self.create_requests: list = []
        self.restore_requests: list[pb2.CreateSandboxRequest] = []
        self.deleted: list[tuple[str, str]] = []
        self.retired_crs: list[tuple[str, str]] = []
        self.deleted_manifests: list[tuple[str, str, str, str, str]] = []
        self.get_by_name: dict[tuple[str, str], object] = {}
        self.get_snapshot_error: Exception | None = None
        self.create_error: Exception | None = None
        self.create_response: object | None = None
        self.delete_error: Exception | None = None
        self.manifest_delete_error: Exception | None = None
        self.manifest_delete_unimplemented: bool = False
        self.get_sandbox_error: Exception | None = None
        self.get_sandbox_error_after_submit: Exception | None = None
        self.get_sandbox_calls: list[tuple[str, str]] = []
        self.sandbox_uid = SANDBOX_UID
        # Per-sandbox limits reported by SandboxInfo.resources.
        self.sandbox_limits: tuple[str, str] | None = None
        self.sandbox_volumes: list = []

    def get_sandbox(self, namespace: str, sandbox_name: str, *, expected_uid: str = ""):
        self.get_sandbox_calls.append((namespace, sandbox_name))
        if self.get_sandbox_error is not None:
            raise self.get_sandbox_error
        if self.create_requests and self.get_sandbox_error_after_submit is not None:
            raise self.get_sandbox_error_after_submit
        if expected_uid and expected_uid != self.sandbox_uid:
            raise FastPathConflict(
                "ABORTED",
                f"Sandbox UID changed: expected {expected_uid}, current {self.sandbox_uid}",
            )

        class _Limits:
            def __init__(self, cpu, memory):
                self.cpu, self.memory = cpu, memory

        class _Resources:
            def __init__(self, limits):
                self.limits = limits

        class _Info:
            ready = True

            def __init__(self, limits, volumes):
                self.resources = _Resources(_Limits(*limits)) if limits else None
                self.volumes = volumes

        class _Response:
            def __init__(self, sandbox):
                self.sandbox = sandbox

        return _Response(_Info(self.sandbox_limits, self.sandbox_volumes))

    def create_sandbox_snapshot(self, request):
        if self.create_error is not None:
            raise self.create_error
        expected_uid = request.sandbox.expected_uid
        if expected_uid and expected_uid != self.sandbox_uid:
            raise FastPathConflict(
                "ABORTED",
                f"Sandbox UID changed: expected {expected_uid}, current {self.sandbox_uid}",
            )
        self.create_requests.append(request)
        if self.create_response is not None:
            return self.create_response

        class _Response:
            snapshot = object()

        return _Response()

    async def create_sandbox_async(
        self, request: pb2.CreateSandboxRequest, *, wait_timeout_millis: int
    ) -> pb2.CreateSandboxResponse:
        self.restore_requests.append(request)
        return pb2.CreateSandboxResponse(sandbox=pb2.SandboxInfo(ready=True))

    def get_sandbox_snapshot(self, namespace: str, snapshot_name: str, *, expected_uid: str = ""):
        if self.get_snapshot_error is not None:
            raise self.get_snapshot_error
        info = self.get_by_name.get((namespace, snapshot_name))
        if info is None:
            raise FastPathNotFound("NOT_FOUND", "no such snapshot")
        return info

    def delete_sandbox_snapshot(
        self,
        namespace: str,
        snapshot_name: str,
        *,
        expected_uid: str = "",
        retain_artifact: bool = False,
    ):
        del expected_uid
        if self.delete_error is not None:
            raise self.delete_error
        if retain_artifact:
            self.retired_crs.append((namespace, snapshot_name))
        else:
            self.deleted.append((namespace, snapshot_name))

    def delete_snapshot_manifest(
        self,
        namespace: str,
        *,
        pool_ref: str,
        manifest_ref: str,
        snapshot_id: str,
        artifact_digest: str = "",
    ):
        if self.manifest_delete_unimplemented:
            raise FastPathError("UNIMPLEMENTED", "unknown method DeleteSnapshotManifest")
        if not pool_ref or not manifest_ref or not snapshot_id:
            raise FastPathInvalidArgument(
                "INVALID_ARGUMENT",
                "pool_ref, manifest_ref, and snapshot_id are required",
            )
        if self.manifest_delete_error is not None:
            raise self.manifest_delete_error
        self.deleted_manifests.append(
            (namespace, pool_ref, manifest_ref, snapshot_id, artifact_digest)
        )


class _Info:
    def __init__(
        self,
        phase,
        message: str = "",
        manifest_ref: str = "",
        template_name: str = "",
        mode=None,
        local_consumable: bool = False,
        artifact_digest: str = "",
        snapshot_id: str = "",
    ):
        self.phase = phase
        self.message = message
        self.manifest_ref = manifest_ref
        self.template_name = template_name
        self.mode = mode
        self.local_consumable = local_consumable
        self.artifact_digest = artifact_digest
        self.snapshot_id = snapshot_id


class _Response:
    def __init__(self, info: _Info):
        self.snapshot = info


class WatchRecordingK8sClient:
    def __init__(self) -> None:
        self.watch_calls: list[tuple[str, str, str, str]] = []
        self.watch_handlers: list = []
        self.stopped = 0
        self.sandbox_crs: dict[tuple[str, str], dict] = {}
        self.sandbox_cr_error: Exception | None = None
        self.custom_object_reads: list[tuple[str, str, str, str, str]] = []

    def watch_custom_objects(self, group, version, namespace, plural, event_handler):
        self.watch_calls.append((group, version, namespace, plural))
        self.watch_handlers.append(event_handler)
        return object()

    def get_custom_object(self, group, version, namespace, plural, name):
        self.custom_object_reads.append((group, version, namespace, plural, name))
        if self.sandbox_cr_error is not None:
            raise self.sandbox_cr_error
        return self.sandbox_crs.get((namespace, name))

    def stop_informers(self) -> None:
        self.stopped += 1


def _sandbox_cr(image: str, *, uid: str = SANDBOX_UID, **spec_fields: object) -> dict:
    return {"metadata": {"uid": uid}, "spec": {"image": image, **spec_fields}}


def _runtime(
    fastpath: FakeFastPathClient | None = None,
    k8s: WatchRecordingK8sClient | None = None,
    repo: SQLiteSnapshotRepository | None = None,
) -> tuple[FastSandboxSnapshotRuntime, FakeFastPathClient, WatchRecordingK8sClient]:
    fastpath = fastpath or FakeFastPathClient()
    k8s = k8s or WatchRecordingK8sClient()
    # Default source image is native; OCI-source tests override it.
    for namespace in ("default", "tenant-a"):
        k8s.sandbox_crs.setdefault((namespace, SANDBOX_ID), _sandbox_cr("alpine:3.19"))
    runtime = FastSandboxSnapshotRuntime(
        cast(FastPathClient, fastpath),
        cast(object, k8s),
        namespace="default",
        lookup_snapshot=repo.get if repo is not None else None,
    )
    return runtime, fastpath, k8s


class _RunningSandboxService:
    @staticmethod
    def get_sandbox(sandbox_id: str) -> dict:
        return {"id": sandbox_id, "status": {"state": "Running"}}


_SnapshotStack = tuple[
    PersistedSnapshotService, SQLiteSnapshotRepository, FakeFastPathClient, WatchRecordingK8sClient
]


@pytest.fixture
def snapshot_stack(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> Iterator[_SnapshotStack]:
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    runtime, fastpath, k8s = _runtime(repo=repo)
    monkeypatch.setattr(
        "opensandbox_server.services.snapshot_restore.get_snapshot_repository", lambda: repo
    )
    service = PersistedSnapshotService(repo, _RunningSandboxService(), snapshot_runtime=runtime)
    try:
        yield service, repo, fastpath, k8s
    finally:
        service.close()


async def _restore_snapshot(
    fastpath: FakeFastPathClient, snapshot_id: str, limits: dict[str, str], *, init: bool = False,
) -> CreateSandboxResponse:
    k8s = Mock(spec=K8sClient)
    k8s.get_cached_custom_object.return_value = None
    k8s.get_custom_object.return_value = {
        "spec": {
            "actionHandlers": [{"name": "runtime-init"}],
            "sandboxResources": {
                "mode": "ResourceAware",
                "cpu": "1",
                "memory": "512Mi",
                "overcommitRatio": {"cpu": "2", "memory": "2"},
            },
        },
    }
    service = FastSandboxService(
        AppConfig(
            runtime=RuntimeConfig(
                type="kubernetes", execd_image="ghcr.io/opensandbox/execd:latest"
            ),
            kubernetes=KubernetesRuntimeConfig(namespace="default"),
        ),
        fastpath_client=cast(FastPathClient, fastpath),
        k8s_client=k8s,
    )
    request = CreateSandboxRequest.model_validate(
        {
            "snapshotId": snapshot_id, "timeout": 600, "resourceLimits": limits,
            "extensions": {"bootstrap.execd.runtime-init": "enable"} if init else {},
            "metadata": {"source-snapshot-id": "forged"},
        }
    )
    return await service.create_sandbox(await resolve_sandbox_image_from_request(request))


def _publish_full_snapshot(fastpath: FakeFastPathClient, snapshot_id: str) -> None:
    name = build_public_snapshot_name(snapshot_id)
    fastpath.get_by_name[("default", name)] = _Response(
        _Info(pb2.SNAPSHOT_PHASE_SUCCEEDED, template_name=name, mode=pb2.SNAPSHOT_MODE_FULL)
    )


@pytest.mark.asyncio
@pytest.mark.parametrize("hops", [1, 2])
async def test_full_snapshot_chain_keeps_runtime_env(snapshot_stack: _SnapshotStack, hops: int):
    service, repo, fastpath, k8s = snapshot_stack
    env = {"MODE": "production"}
    limits = {"cpu": "2", "memory": "1Gi"}
    mapped = map_template_create_request(
        CreateSandboxRequest.model_validate({
            "templateId": "tpl-1", "timeout": 600, "env": env,
            "extensions": {"bootstrap.execd.runtime-init": "enable"},
        }),
        sandbox_id=SANDBOX_ID, namespace="default",
        image_ref="oci://reg/t@sha256:" + "a" * 64, entrypoint=["sh"],
    )
    assert SOURCE_SNAPSHOT_ANNOTATION not in mapped.annotations
    sandbox_id = SANDBOX_ID
    for step in range(hops + 1):
        cr = _sandbox_cr(
            mapped.image, resources={"limits": limits},
            actionBindings=[{"handler": b.handler, "input": b.input} for b in mapped.action_bindings],
        )
        cr["metadata"]["annotations"] = dict(mapped.annotations)
        k8s.sandbox_crs[("default", sandbox_id)] = cr
        created = service.create_snapshot(sandbox_id, CreateSnapshotRequest.model_validate({"mode": "full"}))
        _publish_full_snapshot(fastpath, created.id)
        assert service.get_snapshot(created.id).status.state == SnapshotState.READY.value
        record = repo.get(created.id)
        assert record is not None and record.restore_config.runtime_envs == env
        restored = await _restore_snapshot(fastpath, created.id, limits, init=step == hops)
        sandbox_id = restored.id
        mapped = fastpath.restore_requests[-1]
        assert mapped.annotations[SOURCE_SNAPSHOT_ANNOTATION] == created.id
        bindings = [b for b in mapped.action_bindings if b.handler == "runtime-init"]
        if step < hops:
            assert not bindings
        else:
            assert len(bindings) == 1
            assert json.loads(bindings[0].input)["envs"] == env


@pytest.mark.asyncio
@pytest.mark.parametrize("env", [{"MODE": "production"}, None], ids=["known", "legacy"])
async def test_repeated_full_capture_uses_original_source(snapshot_stack: _SnapshotStack, env):
    service, repo, fastpath, k8s = snapshot_stack
    limits = {"cpu": "2", "memory": "1Gi"}
    repo.create(SnapshotRecord(
        id=SNAPSHOT_ID, source_sandbox_id="original",
        status=SnapshotStatusRecord(state=SnapshotState.READY),
        restore_config=SnapshotRestoreConfig(
            backend="fsb", image="source-template", limits=limits, runtime_envs=env,
        ),
    ))
    _publish_full_snapshot(fastpath, SNAPSHOT_ID)
    restored = await _restore_snapshot(fastpath, SNAPSHOT_ID, limits)
    cr = _sandbox_cr("source-template", resources={"limits": limits})
    cr["metadata"]["annotations"] = dict(fastpath.restore_requests[-1].annotations)
    k8s.sandbox_crs[("default", restored.id)] = cr
    request = CreateSnapshotRequest.model_validate({"mode": "full"})
    first = service.create_snapshot(restored.id, request)
    _publish_full_snapshot(fastpath, first.id)
    assert service.get_snapshot(first.id).status.state == SnapshotState.READY.value
    record = repo.get(first.id)
    assert record is not None and record.restore_config.runtime_envs == env
    if env is None:
        await _restore_snapshot(fastpath, first.id, limits)
        with pytest.raises(HTTPException) as rejected:
            await _restore_snapshot(fastpath, first.id, limits, init=True)
        assert rejected.value.status_code == 400
        assert "lacks captured runtime env" in str(rejected.value.detail)

    repo.delete(SNAPSHOT_ID)
    with pytest.raises(HTTPException) as error:
        service.create_snapshot(restored.id, request)
    assert "source snapshot" in str(error.value.detail)
    assert len(fastpath.create_requests) == 1


def test_full_capture_inherits_auth_but_never_startup_envs(snapshot_stack: _SnapshotStack):
    service, repo, fastpath, k8s = snapshot_stack
    repo.create(SnapshotRecord(
        id=SNAPSHOT_ID, source_sandbox_id="original",
        status=SnapshotStatusRecord(state=SnapshotState.READY),
        restore_config=SnapshotRestoreConfig(
            backend="fsb", execd_auth_enabled=True,
            runtime_envs={"MODE": "production", "EXECD_ENVS": "ignored", "EXECD_ACCESS_TOKEN": "ignored"},
        ),
    ))
    cr = k8s.sandbox_crs[("default", SANDBOX_ID)]
    cr["metadata"]["annotations"] = {SOURCE_SNAPSHOT_ANNOTATION: SNAPSHOT_ID}
    created = service.create_snapshot(SANDBOX_ID, CreateSnapshotRequest.model_validate({}))
    record = repo.get(created.id)
    assert record is not None
    assert record.restore_config.runtime_envs == {"MODE": "production"}
    assert record.restore_config.execd_auth_enabled is True
    assert len(fastpath.create_requests) == 1


@pytest.mark.parametrize("mode, bindings", [
    ("rootfsOnly", []),
    ("full", [{"handler": "runtime-init", "input": '{"envs": {}}'}]),
])
def test_capture_skips_source_lookup_for_rootfs_or_explicit_binding(mode, bindings):
    runtime, _, k8s = _runtime()
    cr = k8s.sandbox_crs[("default", SANDBOX_ID)]
    cr["metadata"]["annotations"] = {SOURCE_SNAPSHOT_ANNOTATION: SNAPSHOT_ID}
    cr["spec"]["actionBindings"] = bindings
    status = runtime.create_snapshot("next", SANDBOX_ID, mode=mode)
    assert status.state == SnapshotState.CREATING
    assert status.runtime_envs == {}


def test_supports_create_snapshot() -> None:
    runtime, _, _ = _runtime()
    assert runtime.supports_create_snapshot() is True


def test_supports_synchronous_create() -> None:
    runtime, _, _ = _runtime()
    assert runtime.supports_synchronous_create() is True


def test_preflight_raises_when_source_sandbox_is_missing() -> None:
    fastpath = FakeFastPathClient()
    fastpath.get_sandbox_error = FastPathNotFound("NOT_FOUND", "no sandbox")
    runtime, _, _ = _runtime(fastpath=fastpath)

    with pytest.raises(SnapshotRuntimePreflightError, match="not found"):
        runtime.preflight_create_snapshot(SANDBOX_ID, namespace="tenant-a")


def test_create_snapshot_submits_intent_without_waiting() -> None:
    runtime, fastpath, _ = _runtime()

    status = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID, namespace="tenant-a")

    assert status.state == SnapshotState.CREATING
    assert status.reason == "snapshot_runtime_submitted"
    assert status.backend == "fsb"
    assert status.resource_limits is None

    request = fastpath.create_requests[0]
    assert request.request_id == build_public_snapshot_name(SNAPSHOT_ID)
    assert request.template_name == build_public_snapshot_name(SNAPSHOT_ID)
    assert request.sandbox.namespaced_name.namespace == "tenant-a"
    assert request.sandbox.namespaced_name.name == SANDBOX_ID
    assert request.sandbox.expected_uid == SANDBOX_UID
    assert request.metadata[SNAPSHOT_ID_METADATA_KEY] == SNAPSHOT_ID


@pytest.mark.parametrize("mode", ["full", "rootfsOnly"])
@pytest.mark.parametrize("image", ["native-template", "oci://registry/template@sha256:abc"])
@pytest.mark.parametrize(
    "payload, expected_envs, expected_auth",
    [
        (None, {}, False),
        ({}, {}, False),
        ({"envs": {}}, {}, False),
        ({"envs": {"EXECD_ENVS": "ignored", "MODE": "prod"}}, {"MODE": "prod"}, False),
        (
            {"envs": {"GREETING": "你好 café", "EMPTY": ""}},
            {"GREETING": "你好 café", "EMPTY": ""},
            False,
        ),
        ({"accessTokenHash": "old-hash"}, {}, True),
        ({"accessTokenVerifier": "old-verifier"}, {}, True),
        ({"accessTokenHash": None}, {}, True),
        (
            {
                "envs": {"A": "1"},
                "accessTokenHash": "old-hash",
                "accessTokenVerifier": "old-verifier",
                "accessToken": "old-raw-token",
            },
            {"A": "1"},
            True,
        ),
    ],
)
def test_create_captures_runtime_init_without_credentials(
    mode, image, payload, expected_envs, expected_auth
) -> None:
    runtime, fastpath, k8s = _runtime()
    source = _sandbox_cr(image)
    if payload is not None:
        source["spec"]["actionBindings"] = [
            {"handler": "runtime-init", "input": json.dumps(payload, ensure_ascii=False)}
        ]
    k8s.sandbox_crs[("default", SANDBOX_ID)] = source
    original = deepcopy(source)

    status = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID, mode=mode)

    assert status.state == SnapshotState.CREATING
    assert status.runtime_envs == expected_envs
    assert status.execd_auth_enabled is expected_auth
    assert len(k8s.custom_object_reads) == 1
    assert source == original
    request = fastpath.create_requests[0]
    assert dict(request.metadata) == {SNAPSHOT_ID_METADATA_KEY: SNAPSHOT_ID}
    serialized = json.dumps(asdict(status)) + str(request)
    for secret in ("old-hash", "old-verifier", "old-raw-token", "accessToken"):
        assert secret not in serialized


@pytest.mark.parametrize(
    "binding",
    [
        {"handler": "runtime-init", "input": "private-payload-not-json"},
        {"handler": "runtime-init", "input": "[]"},
        {"handler": "runtime-init", "input": "null"},
        {"handler": "runtime-init", "input": '"private-payload"'},
        {"handler": "runtime-init", "input": '{"envs": null}'},
        {"handler": "runtime-init", "input": '{"envs": []}'},
        {"handler": "runtime-init", "input": '{"envs": "private-payload"}'},
        {"handler": "runtime-init", "input": '{"envs": {"SECRET": 123}}'},
        {"handler": "runtime-init", "input": '{"envs": {"SECRET": false}}'},
        {"handler": "runtime-init", "input": '{"envs": {"SECRET": null}}'},
        {"handler": "runtime-init", "input": {"envs": {}}},
        {"handler": "runtime-init"},
        {},
        None,
    ],
)
def test_invalid_runtime_init_fails_before_snapshot_rpc(binding, caplog) -> None:
    runtime, fastpath, k8s = _runtime()
    k8s.sandbox_crs[("default", SANDBOX_ID)]["spec"]["actionBindings"] = [binding]

    status = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID)

    assert status.state == SnapshotState.FAILED
    assert fastpath.create_requests == []
    assert fastpath.get_sandbox_calls == []
    assert "private-payload" not in (status.message or "") + caplog.text
    assert "SECRET" not in (status.message or "") + caplog.text


@pytest.mark.parametrize(
    "bindings",
    [
        None, {}, "invalid",
        [
            {"handler": "runtime-init", "input": "{}"},
            {"handler": "runtime-init", "input": "{}"},
        ],
    ],
)
def test_invalid_action_bindings_fail_before_snapshot_rpc(bindings) -> None:
    runtime, fastpath, k8s = _runtime()
    k8s.sandbox_crs[("default", SANDBOX_ID)]["spec"]["actionBindings"] = bindings

    assert runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID).state == SnapshotState.FAILED
    assert fastpath.create_requests == []


@pytest.mark.parametrize("mode", ["full", "rootfsOnly"])
def test_create_captures_spec_envs_execd_access_token_without_replaying_startup_envs(mode) -> None:
    runtime, fastpath, k8s = _runtime()
    source = _sandbox_cr(
        "alpine:3.19",
        envs=[
            {"name": "APP_MODE", "value": "prod"},
            {"name": "EXECD_ENVS", "value": "/etc/sandbox-init.env"},
            {"name": "EXECD_ACCESS_TOKEN", "value": "sha256:v1:secret-verifier-digest"},
        ],
    )
    k8s.sandbox_crs[("default", SANDBOX_ID)] = source

    status = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID, mode=mode)

    assert status.state == SnapshotState.CREATING
    assert status.execd_auth_enabled is True
    assert status.runtime_envs == {}
    serialized = json.dumps(asdict(status)) + str(fastpath.create_requests[0])
    assert "EXECD_ACCESS_TOKEN" not in serialized
    assert "secret-verifier-digest" not in serialized


def test_create_preserves_runtime_init_envs_and_spec_execd_auth() -> None:
    runtime, _fastpath, k8s = _runtime()
    source = _sandbox_cr(
        "alpine:3.19",
        envs=[
            {"name": "EXECD_ENVS", "value": "/etc/sandbox-init.env"},
            {"name": "SPEC_ONLY", "value": "yes"},
            {"name": "EXECD_ACCESS_TOKEN", "value": "sha256:v1:spec-verifier"},
        ],
        actionBindings=[
            {
                "handler": "runtime-init",
                "input": json.dumps({"envs": {"INIT_ONLY": "1"}}),
            }
        ],
    )
    k8s.sandbox_crs[("default", SANDBOX_ID)] = source

    status = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID)

    assert status.state == SnapshotState.CREATING
    assert status.execd_auth_enabled is True
    assert status.runtime_envs == {"INIT_ONLY": "1"}


@pytest.mark.parametrize(
    "envs",
    [
        None,
        {},
        "invalid",
        ["not-a-dict"],
        [{}],
        [{"name": "", "value": "x"}],
        [{"name": "EXECD_ACCESS_TOKEN", "value": 123}],
        [{"name": "EXECD_ACCESS_TOKEN", "value": None}],
        [{"name": "EXECD_ACCESS_TOKEN", "valueFrom": {"secretKeyRef": {"name": "s", "key": "k"}}}],
    ],
)
def test_invalid_spec_envs_fail_before_snapshot_rpc(envs) -> None:
    runtime, fastpath, k8s = _runtime()
    k8s.sandbox_crs[("default", SANDBOX_ID)]["spec"]["envs"] = envs

    assert runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID).state == SnapshotState.FAILED
    assert fastpath.create_requests == []


def test_snapshot_of_image_secure_access_sandbox_with_startup_envs_restores_with_runtime_init() -> None:
    from opensandbox_server.api.schema import ImageSpec
    from opensandbox_server.services.fast_sandbox.create_mapping import (
        UnsupportedFieldError,
        map_create_request,
    )

    runtime, _fastpath, k8s = _runtime()
    k8s.sandbox_crs[("default", SANDBOX_ID)] = _sandbox_cr(
        "alpine:3.19",
        envs=[
            {"name": "APP", "value": "1"},
            {"name": "EXECD_ENVS", "value": "/etc/sandbox-init.env"},
            {"name": "EXECD_ACCESS_TOKEN", "value": "sha256:v1:source-verifier"},
        ],
    )

    status = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID)
    assert status.execd_auth_enabled is True
    assert status.runtime_envs == {}

    restore_without_init = CreateSandboxRequest.model_validate(
        {"snapshotId": SNAPSHOT_ID, "timeout": 600, "entrypoint": ["/bin/sh"]}
    )
    restore_without_init.image = ImageSpec(uri="snapshot-image")
    restore_without_init._resolved_snapshot_runtime_envs = status.runtime_envs
    restore_without_init._resolved_snapshot_execd_auth_enabled = status.execd_auth_enabled
    with pytest.raises(UnsupportedFieldError, match="rebind execd credentials"):
        map_create_request(
            restore_without_init,
            sandbox_id="fsb-restored-1",
            namespace="default",
            fastpath_resource_pool="default-pool",
        )

    restore_with_init = CreateSandboxRequest.model_validate(
        {
            "snapshotId": SNAPSHOT_ID,
            "timeout": 600,
            "entrypoint": ["/bin/sh"],
            "env": {"EXTRA": "2"},
            "extensions": {"bootstrap.execd.runtime-init": "enable"},
        }
    )
    restore_with_init.image = ImageSpec(uri="snapshot-image")
    restore_with_init._resolved_snapshot_runtime_envs = status.runtime_envs
    restore_with_init._resolved_snapshot_execd_auth_enabled = status.execd_auth_enabled
    mapped = map_create_request(
        restore_with_init,
        sandbox_id="fsb-restored-2",
        namespace="default",
        fastpath_resource_pool="default-pool",
        execd_access_token_verifier="sha256:v1:fresh-verifier",
    )
    runtime_init = next(b for b in mapped.action_bindings if b.handler == "runtime-init")
    payload = json.loads(runtime_init.input)
    assert payload["envs"] == {"EXTRA": "2"}
    assert payload["accessTokenVerifier"] == "sha256:v1:fresh-verifier"
    assert "source-verifier" not in runtime_init.input
    assert "EXECD_ENVS" not in runtime_init.input


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("snapshot_request", "live_read_error"),
    [
        (
            CreateSnapshotRequest.model_validate({}),
            FastPathError("UNAVAILABLE", "fastlet unavailable"),
        ),
        (
            CreateSnapshotRequest.model_validate({"mode": "full"}),
            FastPathNotFound("NOT_FOUND", "source sandbox gone"),
        ),
    ],
    ids=["omitted-unavailable", "explicit-full-source-gone"],
)
async def test_full_snapshot_replays_source_limits_when_live_read_fails(
    snapshot_stack: _SnapshotStack,
    snapshot_request: CreateSnapshotRequest,
    live_read_error: FastPathError,
) -> None:
    service, repo, fastpath, k8s = snapshot_stack
    k8s.sandbox_crs[("default", SANDBOX_ID)] = _sandbox_cr(
        "alpine:3.19", resources={"limits": {"cpu": 2, "memory": "1Gi"}}
    )
    fastpath.get_sandbox_error_after_submit = live_read_error

    created = service.create_snapshot(SANDBOX_ID, snapshot_request)
    reads_at_submission = fastpath.get_sandbox_calls.copy()
    assert fastpath.create_requests[0].sandbox.expected_uid == SANDBOX_UID
    _publish_full_snapshot(fastpath, created.id)

    assert service.get_snapshot(created.id).status.state == SnapshotState.READY.value
    limits = {"cpu": "2", "memory": "1Gi"}
    restored = await _restore_snapshot(fastpath, created.id, limits)

    record = repo.get(created.id)
    assert record is not None
    assert record.status.state == SnapshotState.READY
    assert record.restore_config.limits == limits
    assert reads_at_submission == [("default", SANDBOX_ID)]
    assert restored.status.state == "Running"
    assert len(fastpath.restore_requests) == 1
    restored_limits = fastpath.restore_requests[0].resources.limits
    assert (restored_limits.cpu, restored_limits.memory) == ("2", "1Gi")

    with pytest.raises(HTTPException) as mismatch:
        await _restore_snapshot(fastpath, created.id, {"cpu": "1", "memory": "512Mi"})
    assert mismatch.value.status_code == 400
    detail = cast(dict[str, str], mismatch.value.detail)
    assert "the snapshot's recorded" in detail["message"]
    assert len(fastpath.restore_requests) == 1


def test_full_snapshot_rejects_stale_source_cr_for_recreated_sandbox(
    snapshot_stack: _SnapshotStack,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    service, repo, fastpath, k8s = snapshot_stack
    source = ("default", SANDBOX_ID)
    k8s.sandbox_crs[source] = _sandbox_cr(
        "alpine:3.19", uid="previous-uid", resources={"limits": {"cpu": "1", "memory": "512Mi"}}
    )
    probe = Mock(side_effect=FastPathError("UNAVAILABLE", "snapshot lookup unavailable"))
    monkeypatch.setattr(fastpath, "get_sandbox_snapshot", probe)
    snapshot_request = CreateSnapshotRequest.model_validate({"mode": "full"})

    with pytest.raises(HTTPException) as failed:
        service.create_snapshot(SANDBOX_ID, snapshot_request)

    assert failed.value.status_code == 500
    detail = cast(dict[str, str], failed.value.detail)
    assert detail["code"] == "SNAPSHOT::RUNTIME_CREATE_FAILED"
    assert "Sandbox UID changed" in detail["message"]
    assert k8s.custom_object_reads == [
        ("sandbox.fast.io", "v1alpha2", "default", "sandboxes", SANDBOX_ID)
    ]
    assert fastpath.create_requests == []
    probe.assert_not_called()
    assert repo.list(SnapshotListQuery()).total_items == 0


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "fault", ["unavailable", "not-found", "missing-uid", "cpu-only", "memory-only"]
)
async def test_full_snapshot_retries_after_source_configuration_can_be_confirmed(
    snapshot_stack: _SnapshotStack, fault: str
) -> None:
    service, repo, fastpath, k8s = snapshot_stack
    source = ("default", SANDBOX_ID)
    limits = {"cpu": "2", "memory": "1Gi"}
    if fault == "unavailable":
        k8s.sandbox_cr_error = RuntimeError("Kubernetes API unavailable")
    elif fault == "not-found":
        del k8s.sandbox_crs[source]
    elif fault == "missing-uid":
        k8s.sandbox_crs[source] = {"spec": {"image": "alpine:3.19", "resources": {"limits": limits}}}
    else:
        key = fault.removesuffix("-only")
        k8s.sandbox_crs[source] = _sandbox_cr(
            "alpine:3.19", resources={"limits": {key: limits[key]}}
        )

    with pytest.raises(HTTPException) as failed:
        service.create_snapshot(SANDBOX_ID, CreateSnapshotRequest.model_validate({}))
    assert failed.value.status_code == 500
    detail = cast(dict[str, str], failed.value.detail)
    assert detail["code"] == "SNAPSHOT::RUNTIME_CREATE_FAILED"
    assert fastpath.create_requests == []
    assert repo.list(SnapshotListQuery()).total_items == 0

    k8s.sandbox_cr_error = None
    k8s.sandbox_crs[source] = _sandbox_cr("alpine:3.19", resources={"limits": limits})
    created = service.create_snapshot(SANDBOX_ID, CreateSnapshotRequest.model_validate({}))
    _publish_full_snapshot(fastpath, created.id)

    assert len(fastpath.create_requests) == 1
    assert repo.list(SnapshotListQuery()).total_items == 1
    assert service.get_snapshot(created.id).status.state == SnapshotState.READY.value
    await _restore_snapshot(fastpath, created.id, limits)
    restored_limits = fastpath.restore_requests[0].resources.limits
    assert (restored_limits.cpu, restored_limits.memory) == ("2", "1Gi")


@pytest.mark.asyncio
@pytest.mark.parametrize("replaced", [False, True], ids=["same-uid", "recreated-source"])
async def test_unconfirmed_full_snapshot_retries_with_original_source(
    snapshot_stack: _SnapshotStack, monkeypatch: pytest.MonkeyPatch, replaced: bool
) -> None:
    service, repo, fastpath, k8s = snapshot_stack
    limits = {"cpu": "2", "memory": "1Gi"}
    source = ("default", SANDBOX_ID)
    k8s.sandbox_crs[source] = _sandbox_cr("alpine:3.19", resources={"limits": limits})
    attempts = Mock(wraps=fastpath.create_sandbox_snapshot)
    monkeypatch.setattr(fastpath, "create_sandbox_snapshot", attempts)
    fastpath.create_error = FastPathError("UNAVAILABLE", "snapshot submission unavailable")
    fastpath.get_snapshot_error = FastPathError("UNAVAILABLE", "snapshot lookup unavailable")

    created = service.create_snapshot(SANDBOX_ID, CreateSnapshotRequest.model_validate({}))
    record = repo.get(created.id)
    assert record is not None and record.status.state == SnapshotState.CREATING
    assert record.restore_config.limits == limits
    assert fastpath.create_requests == []

    fastpath.create_error = None
    if replaced:
        fastpath.sandbox_uid = "replacement-uid"
        k8s.sandbox_crs[source] = _sandbox_cr(
            "oci://registry.example.com/templates/replacement",
            uid=fastpath.sandbox_uid,
            resources={"limits": {"cpu": "1", "memory": "512Mi"}},
        )
    else:
        k8s.sandbox_cr_error = RuntimeError("source CR unavailable during retry")
    service.recover_unfinished_snapshots()

    assert attempts.call_count == 2
    initial, retry = (call.args[0] for call in attempts.call_args_list)
    assert retry == initial
    assert retry.sandbox.expected_uid == SANDBOX_UID
    fastpath.get_snapshot_error = None
    if replaced:
        assert fastpath.create_requests == []
        assert service.get_snapshot(created.id).status.state == SnapshotState.FAILED.value
        return

    assert fastpath.create_requests == [initial]
    fastpath.get_sandbox_error_after_submit = FastPathNotFound("NOT_FOUND", "source sandbox gone")
    _publish_full_snapshot(fastpath, created.id)
    assert service.get_snapshot(created.id).status.state == SnapshotState.READY.value
    ready = repo.get(created.id)
    assert ready is not None and ready.restore_config.limits == limits
    restored = await _restore_snapshot(fastpath, created.id, limits)
    assert restored.status.state == "Running"
    restored_limits = fastpath.restore_requests[0].resources.limits
    assert (restored_limits.cpu, restored_limits.memory) == ("2", "1Gi")


@pytest.mark.asyncio
@pytest.mark.parametrize("legacy", [False, True], ids=["pool-default-source", "legacy-ready"])
async def test_full_snapshot_without_overrides_restores_with_pool_defaults(
    snapshot_stack: _SnapshotStack, legacy: bool
) -> None:
    service, repo, fastpath, _ = snapshot_stack
    if legacy:
        snapshot_id = SNAPSHOT_ID
        repo.create(
            SnapshotRecord(
                id=snapshot_id,
                source_sandbox_id=SANDBOX_ID,
                status=SnapshotStatusRecord(state=SnapshotState.READY),
            )
        )
        with closing(sqlite3.connect(repo.db_path)) as conn, conn:
            conn.execute(
                "UPDATE snapshots SET restore_config = ? WHERE id = ?",
                ('{"image": "legacy-template", "backend": "fsb", "runtime_envs": {}}', snapshot_id),
            )
    else:
        created = service.create_snapshot(SANDBOX_ID, CreateSnapshotRequest.model_validate({}))
        snapshot_id = created.id
        fastpath.sandbox_uid = "replacement-uid"
        fastpath.sandbox_limits = ("2", "1Gi")
        _publish_full_snapshot(fastpath, snapshot_id)
        assert service.get_snapshot(snapshot_id).status.state == SnapshotState.READY.value

    record = repo.get(snapshot_id)
    assert record is not None
    assert record.restore_config.limits is None
    restored = await _restore_snapshot(fastpath, snapshot_id, {"cpu": "1", "memory": "512Mi"})
    assert restored.status.state == "Running"
    assert not fastpath.restore_requests[0].HasField("resources")


@pytest.mark.asyncio
@pytest.mark.parametrize("stale_cr", [False, True], ids=["intent-exists", "stale-source-cr"])
async def test_unfinished_full_snapshot_recovers_source_limits_when_it_becomes_ready(
    snapshot_stack: _SnapshotStack,
    stale_cr: bool,
) -> None:
    service, repo, fastpath, k8s = snapshot_stack
    repo.create(
        SnapshotRecord(
            id=SNAPSHOT_ID,
            source_sandbox_id=SANDBOX_ID,
            restore_config=SnapshotRestoreConfig(runtime_envs={}),
        )
    )
    snapshot_name = build_public_snapshot_name(SNAPSHOT_ID)
    fastpath.get_by_name[("default", snapshot_name)] = _Response(_Info(pb2.SNAPSHOT_PHASE_CREATING))
    if stale_cr:
        k8s.sandbox_crs[("default", SANDBOX_ID)] = _sandbox_cr("alpine:3.19", uid="previous-uid")
    else:
        # Adding expected_uid changes the intent hash when replaying a pre-upgrade request.
        fastpath.create_error = FastPathConflict("ALREADY_EXISTS", "snapshot intent already exists")
    service.recover_unfinished_snapshots()
    assert service.get_snapshot(SNAPSHOT_ID).status.state == SnapshotState.CREATING.value
    fastpath.sandbox_limits = ("2", "1Gi")
    _publish_full_snapshot(fastpath, SNAPSHOT_ID)

    assert service.get_snapshot(SNAPSHOT_ID).status.state == SnapshotState.READY.value
    record = repo.get(SNAPSHOT_ID)
    assert record is not None
    limits = {"cpu": "2", "memory": "1Gi"}
    assert record.restore_config.limits == limits
    restored = await _restore_snapshot(fastpath, SNAPSHOT_ID, limits)
    assert restored.status.state == "Running"
    restored_limits = fastpath.restore_requests[0].resources.limits
    assert (restored_limits.cpu, restored_limits.memory) == ("2", "1Gi")


def test_create_snapshot_maps_fastpath_errors_to_failed() -> None:
    fastpath = FakeFastPathClient()
    fastpath.create_error = FastPathNotFound("NOT_FOUND", "sandbox gone")
    runtime, _, _ = _runtime(fastpath=fastpath)

    status = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID)

    assert status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_runtime_create_failed"


@pytest.mark.parametrize(
    "phase",
    [pb2.SNAPSHOT_PHASE_PUBLISHING, pb2.SNAPSHOT_PHASE_FAILED],
    ids=["publishing", "failed"],
)
def test_create_snapshot_reports_snapshot_persisted_before_the_error(phase: int) -> None:
    # The request is durable and idempotent by request_id: when the reply is
    # lost (e.g. the client deadline expires), the snapshot may already exist.
    # It is reported as submitted even if it already failed, so the service
    # writes its row instead of leaving it without a record.
    fastpath = FakeFastPathClient()
    fastpath.create_error = FastPathError("DEADLINE_EXCEEDED", "deadline exceeded")
    fastpath.get_by_name[("tenant-a", build_public_snapshot_name(SNAPSHOT_ID))] = _Response(
        _Info(phase)
    )
    runtime, _, k8s = _runtime(fastpath=fastpath)
    k8s.sandbox_crs[("tenant-a", SANDBOX_ID)] = _sandbox_cr(
        "alpine:3.19", resources={"limits": {"cpu": "2", "memory": "1Gi"}}
    )

    status = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID, namespace="tenant-a")

    assert status.state == SnapshotState.CREATING
    assert status.reason == "snapshot_runtime_submitted"
    assert status.resource_limits == {"cpu": "2", "memory": "1Gi"}


@pytest.mark.parametrize(
    ("create_error", "probe_unavailable"),
    [
        (FastPathError("DEADLINE_EXCEEDED", "deadline exceeded"), False),
        (FastPathConflict("ABORTED", "StaleGeneration: snapshot assignment changed"), True),
    ],
    ids=["lost-reply", "post-write-abort-with-unavailable-probe"],
)
def test_service_records_a_recovered_snapshot_that_already_failed(
    snapshot_stack: _SnapshotStack,
    monkeypatch: pytest.MonkeyPatch,
    create_error: FastPathError,
    probe_unavailable: bool,
) -> None:
    service, repo, fastpath, _ = snapshot_stack
    fastpath.create_error = create_error
    failed_snapshot = _Response(_Info(pb2.SNAPSHOT_PHASE_FAILED, message="commit job crashed"))
    probe = Mock(return_value=failed_snapshot)
    if probe_unavailable:
        probe.side_effect = [FastPathError("UNAVAILABLE", "snapshot lookup unavailable"), failed_snapshot]
    monkeypatch.setattr(fastpath, "get_sandbox_snapshot", probe)
    # The create succeeds and writes the row; reading it converges the row to
    # the snapshot's real state, and the snapshot is kept for delete to clean up.
    created = service.create_snapshot(
        SANDBOX_ID, CreateSnapshotRequest(name="lost-reply", mode=None)
    )
    record = repo.get(created.id)
    assert record is not None and record.status.state == SnapshotState.CREATING
    probe.assert_called_once()
    snapshot = service.get_snapshot(created.id)

    assert snapshot.status.state == SnapshotState.FAILED.value
    assert fastpath.deleted == []


def test_create_snapshot_fails_when_no_snapshot_was_persisted() -> None:
    fastpath = FakeFastPathClient()
    fastpath.create_error = FastPathError("DEADLINE_EXCEEDED", "deadline exceeded")
    runtime, _, _ = _runtime(fastpath=fastpath)

    status = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID, namespace="tenant-a")

    assert status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_runtime_create_failed"
    assert "deadline exceeded" in (status.message or "")


def test_create_snapshot_is_submitted_when_the_probe_also_fails() -> None:
    # Only NotFound proves the snapshot was never persisted. If FastPath is
    # restarting, the probe fails like the create did; report it as submitted
    # so the row is written and converges, instead of risking an orphan.
    fastpath = FakeFastPathClient()
    fastpath.create_error = FastPathError("UNAVAILABLE", "connection refused")
    fastpath.get_snapshot_error = FastPathError("UNAVAILABLE", "connection refused")
    runtime, _, _ = _runtime(fastpath=fastpath)

    status = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID, namespace="tenant-a")

    assert status.state == SnapshotState.CREATING
    assert status.reason == "snapshot_runtime_submitted"


def test_create_snapshot_maps_failed_precondition_to_conflict() -> None:
    fastpath = FakeFastPathClient()
    fastpath.create_error = FastPathError(
        "FAILED_PRECONDITION",
        'Sandbox already has snapshot "osb-snap-other"',
    )
    runtime, _, _ = _runtime(fastpath=fastpath)

    status = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID)

    assert status.state == SnapshotState.FAILED
    assert status.reason == SNAPSHOT_CREATE_CONFLICT_REASON
    assert "already has snapshot" in (status.message or "")


def test_create_snapshot_reads_source_sandbox_cr_for_encoding() -> None:
    runtime, fastpath, k8s = _runtime()

    status = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID, namespace="tenant-a")

    assert status.state == SnapshotState.CREATING
    assert k8s.custom_object_reads == [
        ("sandbox.fast.io", "v1alpha2", "tenant-a", "sandboxes", SANDBOX_ID)
    ]
    # Native source image: the template-name index key is required.
    assert fastpath.create_requests[0].template_name == build_public_snapshot_name(SNAPSHOT_ID)


def test_create_snapshot_oci_source_omits_template_name() -> None:
    fastpath = FakeFastPathClient()
    k8s = WatchRecordingK8sClient()
    k8s.sandbox_crs[("tenant-a", SANDBOX_ID)] = _sandbox_cr(
        "oci://registry.example.com/sandbox/templates@sha256:abc123"
    )
    runtime, fastpath, _ = _runtime(fastpath=fastpath, k8s=k8s)

    status = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID, namespace="tenant-a")

    assert status.state == SnapshotState.CREATING
    request = fastpath.create_requests[0]
    assert request.template_name == ""


def test_preflight_accepts_rootfs_only_for_native_source() -> None:
    runtime, _, _ = _runtime()  # default source image is native

    # Native (S3 artifact) sandboxes take the same preflight as OCI ones:
    # mode compatibility is gated authoritatively by fast-sandbox.
    runtime.preflight_create_snapshot(SANDBOX_ID, namespace="default", mode="rootfsOnly")


def test_preflight_accepts_rootfs_only_for_oci_source() -> None:
    fastpath = FakeFastPathClient()
    k8s = WatchRecordingK8sClient()
    k8s.sandbox_crs[("default", SANDBOX_ID)] = _sandbox_cr("oci://reg.example.com/tpl@sha256:a")
    runtime, _, _ = _runtime(fastpath=fastpath, k8s=k8s)

    runtime.preflight_create_snapshot(SANDBOX_ID, namespace="default", mode="rootfsOnly")


def test_preflight_rejects_full_snapshot_for_volume_attached_sandbox() -> None:
    fastpath = FakeFastPathClient()
    fastpath.sandbox_volumes = [
        pb2.SandboxVolume(
            name="ws",
            claim_name="ws-claim",
            size_bytes=64 * 1024 * 1024,
            mounts=[pb2.SandboxVolumeMount(mount_path="/workspace")],
        )
    ]
    runtime, _, _ = _runtime(fastpath=fastpath)

    with pytest.raises(SnapshotRuntimePreflightError, match="attached volumes"):
        runtime.preflight_create_snapshot(SANDBOX_ID, namespace="default", mode="full")

    # RootfsOnly remains allowed on volume-attached sandboxes.
    runtime.preflight_create_snapshot(SANDBOX_ID, namespace="default", mode="rootfsOnly")


def test_create_snapshot_passes_rootfs_only_mode() -> None:
    fastpath = FakeFastPathClient()
    fastpath.sandbox_limits = ("2", "1Gi")
    k8s = WatchRecordingK8sClient()
    k8s.sandbox_crs[("default", SANDBOX_ID)] = _sandbox_cr(
        "oci://reg.example.com/tpl@sha256:a", poolRef="pool-fc"
    )
    runtime, fastpath, _ = _runtime(fastpath=fastpath, k8s=k8s)

    status = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID, mode="rootfsOnly")

    assert status.state == SnapshotState.CREATING
    assert status.mode == "rootfsOnly"
    assert status.pool_ref == "pool-fc"
    assert status.resource_limits == {"cpu": "2", "memory": "1Gi"}
    request = fastpath.create_requests[0]
    assert request.mode == pb2.SNAPSHOT_MODE_ROOTFS_ONLY
    assert request.sandbox.expected_uid == SANDBOX_UID


def test_create_snapshot_passes_rootfs_only_mode_for_native_source() -> None:
    # Native publishes under the template-name index key, so a native
    # rootfsOnly request must carry both the mode and the template name.
    runtime, fastpath, _ = _runtime()  # default source image is native

    status = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID, mode="rootfsOnly")

    assert status.state == SnapshotState.CREATING
    assert status.mode == "rootfsOnly"
    request = fastpath.create_requests[0]
    assert request.mode == pb2.SNAPSHOT_MODE_ROOTFS_ONLY
    assert request.template_name == build_public_snapshot_name(SNAPSHOT_ID)


def test_create_snapshot_leaves_mode_unspecified_by_default() -> None:
    runtime, fastpath, _ = _runtime()

    status = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID, mode=None)

    assert status.state == SnapshotState.CREATING
    assert status.mode is None
    assert fastpath.create_requests[0].mode == pb2.SNAPSHOT_MODE_UNSPECIFIED


def test_inspect_maps_rootfs_only_mode() -> None:
    fastpath = FakeFastPathClient()
    fastpath.get_by_name[("default", build_public_snapshot_name(SNAPSHOT_ID))] = _Response(
        _Info(
            pb2.SNAPSHOT_PHASE_SUCCEEDED,
            manifest_ref="oci://reg.example.com/snap/files@sha256:b",
            mode=pb2.SNAPSHOT_MODE_ROOTFS_ONLY,
        )
    )
    runtime, _, _ = _runtime(fastpath=fastpath)

    status = runtime.inspect_snapshot(SNAPSHOT_ID)

    assert status.state == SnapshotState.READY
    assert status.mode == "rootfsOnly"


def test_inspect_treats_unspecified_mode_as_unknown() -> None:
    fastpath = FakeFastPathClient()
    fastpath.get_by_name[("default", build_public_snapshot_name(SNAPSHOT_ID))] = _Response(
        _Info(
            pb2.SNAPSHOT_PHASE_SUCCEEDED,
            manifest_ref="oci://reg.example.com/snap/files@sha256:b",
            mode=pb2.SNAPSHOT_MODE_UNSPECIFIED,
        )
    )
    runtime, _, _ = _runtime(fastpath=fastpath)

    status = runtime.inspect_snapshot(SNAPSHOT_ID)

    assert status.state == SnapshotState.READY
    assert status.mode is None


def test_create_snapshot_unreadable_sandbox_cr_fails_without_rpc(caplog) -> None:
    fastpath = FakeFastPathClient()
    k8s = WatchRecordingK8sClient()
    k8s.sandbox_cr_error = KeyError("api unavailable")
    runtime, fastpath, _ = _runtime(fastpath=fastpath, k8s=k8s)

    status = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID)

    assert status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_runtime_create_failed"
    assert "configuration could not be read" in (status.message or "")
    assert "api unavailable" not in (status.message or "") + caplog.text
    assert fastpath.create_requests == []


def test_inspect_maps_succeeded_phase_to_ready_with_template_name_image() -> None:
    fastpath = FakeFastPathClient()
    snapshot_name = build_public_snapshot_name(SNAPSHOT_ID)
    fastpath.get_by_name[("tenant-a", snapshot_name)] = _Response(
        _Info(
            pb2.SNAPSHOT_PHASE_SUCCEEDED,
            manifest_ref="s3://bucket/manifests/abc.json",
            template_name=snapshot_name,
        )
    )
    runtime, _, _ = _runtime(fastpath=fastpath)

    status = runtime.inspect_snapshot(SNAPSHOT_ID, namespace="tenant-a")

    # The restore image is the template name (the published index key), not
    # the raw manifest_ref URI.
    assert status.state == SnapshotState.READY
    assert status.image == snapshot_name
    assert status.backend == "fsb"
    assert status.reason == "snapshot_runtime_ready"


def test_inspect_fails_when_succeeded_without_template_name() -> None:
    fastpath = FakeFastPathClient()
    fastpath.get_by_name[("default", build_public_snapshot_name(SNAPSHOT_ID))] = _Response(
        _Info(pb2.SNAPSHOT_PHASE_SUCCEEDED, manifest_ref="s3://bucket/manifests/abc.json")
    )
    runtime, _, _ = _runtime(fastpath=fastpath)

    status = runtime.inspect_snapshot(SNAPSHOT_ID)

    assert status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_runtime_missing_image"


def test_inspect_succeeded_oci_manifest_restores_from_manifest_ref() -> None:
    fastpath = FakeFastPathClient()
    manifest_ref = "oci://registry.example.com/sandbox/snapshots@sha256:def456"
    fastpath.get_by_name[("default", build_public_snapshot_name(SNAPSHOT_ID))] = _Response(
        _Info(pb2.SNAPSHOT_PHASE_SUCCEEDED, manifest_ref=manifest_ref, template_name="")
    )
    runtime, _, _ = _runtime(fastpath=fastpath)

    status = runtime.inspect_snapshot(SNAPSHOT_ID)

    assert status.state == SnapshotState.READY
    assert status.image == manifest_ref
    assert status.backend == "fsb"
    assert status.reason == "snapshot_runtime_ready"


def test_inspect_succeeded_without_template_name_or_oci_manifest_fails() -> None:
    fastpath = FakeFastPathClient()
    fastpath.get_by_name[("default", build_public_snapshot_name(SNAPSHOT_ID))] = _Response(
        _Info(pb2.SNAPSHOT_PHASE_SUCCEEDED, manifest_ref="", template_name="")
    )
    runtime, _, _ = _runtime(fastpath=fastpath)

    status = runtime.inspect_snapshot(SNAPSHOT_ID)

    assert status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_runtime_missing_image"


def test_inspect_maps_failed_phase_with_message() -> None:
    fastpath = FakeFastPathClient()
    fastpath.get_by_name[("default", build_public_snapshot_name(SNAPSHOT_ID))] = _Response(
        _Info(pb2.SNAPSHOT_PHASE_FAILED, message="commit job crashed")
    )
    runtime, _, _ = _runtime(fastpath=fastpath)

    status = runtime.inspect_snapshot(SNAPSHOT_ID)

    assert status.state == SnapshotState.FAILED
    assert status.message == "commit job crashed"


def test_inspect_maps_nonterminal_phases_to_creating() -> None:
    fastpath = FakeFastPathClient()
    fastpath.get_by_name[("default", build_public_snapshot_name(SNAPSHOT_ID))] = _Response(
        _Info(pb2.SNAPSHOT_PHASE_PUBLISHING)
    )
    runtime, _, _ = _runtime(fastpath=fastpath)

    status = runtime.inspect_snapshot(SNAPSHOT_ID)

    assert status.state == SnapshotState.CREATING
    assert status.reason == "snapshot_runtime_in_progress"


def test_inspect_maps_missing_snapshot_to_failed() -> None:
    runtime, _, _ = _runtime()

    status = runtime.inspect_snapshot(SNAPSHOT_ID)

    assert status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_recovery_missing_snapshot"


def test_delete_snapshot_deletes_by_namespaced_name() -> None:
    runtime, fastpath, _ = _runtime()

    runtime.delete_snapshot(SNAPSHOT_ID, namespace="tenant-a")

    assert fastpath.deleted == [("tenant-a", build_public_snapshot_name(SNAPSHOT_ID))]


def test_start_status_watch_registers_namespaces_and_invokes_callback() -> None:
    k8s = WatchRecordingK8sClient()
    runtime, _, _ = _runtime(k8s=k8s)
    observed: list[tuple[str, str]] = []

    runtime.start_status_watch(
        lambda snapshot_id, namespace: observed.append((snapshot_id, namespace)),
        namespaces=["tenant-a"],
    )
    cr = {
        "metadata": {
            "name": build_public_snapshot_name(SNAPSHOT_ID),
            "namespace": "tenant-a",
            "labels": {SNAPSHOT_ID_LABEL_KEY: SNAPSHOT_ID},
        }
    }
    k8s.watch_handlers[0]("MODIFIED", cr)

    assert PLURAL == "sandboxsnapshots"
    assert k8s.watch_calls == [
        ("sandbox.fast.io", "v1alpha2", "default", PLURAL),
        ("sandbox.fast.io", "v1alpha2", "tenant-a", PLURAL),
    ]
    assert observed == [(SNAPSHOT_ID, "tenant-a")]


def test_watch_callback_falls_back_to_name_derived_snapshot_id() -> None:
    k8s = WatchRecordingK8sClient()
    runtime, _, _ = _runtime(k8s=k8s)
    observed: list[tuple[str, str]] = []
    runtime.start_status_watch(lambda s, ns: observed.append((s, ns)))

    cr = {
        "metadata": {
            "name": build_public_snapshot_name(SNAPSHOT_ID),
            "namespace": "default",
        }
    }
    k8s.watch_handlers[0]("SYNC", cr)

    assert observed == [(SNAPSHOT_ID, "default")]


def test_watch_ignores_unrecognized_objects() -> None:
    k8s = WatchRecordingK8sClient()
    runtime, _, _ = _runtime(k8s=k8s)
    observed: list[tuple[str, str]] = []
    runtime.start_status_watch(lambda s, ns: observed.append((s, ns)))

    k8s.watch_handlers[0]("MODIFIED", {"metadata": {"name": "unrelated"}})
    k8s.watch_handlers[0]("MODIFIED", "not-a-dict")

    assert observed == []


def test_snapshot_id_from_crd_prefers_label_over_name() -> None:
    cr = {
        "metadata": {
            "name": build_public_snapshot_name(SNAPSHOT_ID),
            "labels": {SNAPSHOT_ID_LABEL_KEY: "explicit-id"},
        }
    }

    assert snapshot_id_from_crd(cr) == "explicit-id"


def test_close_stops_informers_when_client_supports_it() -> None:
    k8s = WatchRecordingK8sClient()
    runtime, _, _ = _runtime(k8s=k8s)

    runtime.close()

    assert k8s.stopped == 1


@pytest.mark.parametrize("mode", ["full", "rootfsOnly"])
@pytest.mark.parametrize("image", ["native-template", "oci://registry/template@sha256:abc"])
@pytest.mark.parametrize("envs", [{}, {"GREETING": "你好 café", "EMPTY": ""}])
@pytest.mark.parametrize("auth_enabled", [False, True])
def test_ready_preserves_captured_config_after_source_deletion(
    tmp_path, mode, image, envs, auth_enabled
) -> None:
    runtime, fastpath, k8s = _runtime()
    payload = {"envs": envs}
    if auth_enabled:
        payload.update(
            accessTokenHash="old-hash", accessTokenVerifier="old-verifier",
            accessToken="old-raw-token",
        )
    k8s.sandbox_crs[("default", SANDBOX_ID)] = _sandbox_cr(
        image,
        actionBindings=[{"handler": "runtime-init", "input": json.dumps(payload)}],
        resources={"limits": {"cpu": "2", "memory": "1Gi"}},
    )
    fastpath.sandbox_limits = ("2", "1Gi")

    class _SandboxService:
        @staticmethod
        def get_sandbox(sandbox_id: str):
            return {"id": sandbox_id, "status": {"state": "Running"}}

    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    service = PersistedSnapshotService(repo, _SandboxService(), snapshot_runtime=runtime)
    try:
        created = service.create_snapshot(SANDBOX_ID, CreateSnapshotRequest(mode=mode))
        stored = repo.get(created.id)
        assert stored.status.state == SnapshotState.CREATING
        assert stored.restore_config.runtime_envs == envs
        assert stored.restore_config.execd_auth_enabled is auth_enabled
        with repo._connect() as conn:
            metadata = conn.execute("SELECT restore_config FROM snapshots").fetchone()[0]
        for secret in ("old-hash", "old-verifier", "old-raw-token", "accessToken"):
            assert secret not in metadata

        k8s.sandbox_crs.clear()
        k8s.sandbox_cr_error = KeyError("source deleted")
        fastpath.get_sandbox_error = FastPathNotFound("NOT_FOUND", "source deleted")
        snapshot_name = build_public_snapshot_name(created.id)
        restore_image = (
            "oci://registry/snapshot@sha256:def" if image.startswith("oci://") else snapshot_name
        )
        fastpath.get_by_name[("default", snapshot_name)] = _Response(
            _Info(
                pb2.SNAPSHOT_PHASE_SUCCEEDED,
                template_name="" if image.startswith("oci://") else restore_image,
                manifest_ref=restore_image if image.startswith("oci://") else "",
                mode=(
                    pb2.SNAPSHOT_MODE_ROOTFS_ONLY
                    if mode == "rootfsOnly" else pb2.SNAPSHOT_MODE_FULL
                ),
            )
        )
        status = runtime.inspect_snapshot(created.id, source_sandbox_id=SANDBOX_ID)
        assert status.state == SnapshotState.READY
        assert status.runtime_envs is None
        assert service.get_snapshot(created.id).status.state == "Ready"
        ready = repo.get(created.id)
        assert ready.restore_config.runtime_envs == envs
        assert ready.restore_config.execd_auth_enabled is auth_enabled
        assert ready.restore_config.limits == {"cpu": "2", "memory": "1Gi"}
        assert ready.restore_config.image == restore_image
        assert len(k8s.custom_object_reads) == 1
    finally:
        service.close()


def test_inspect_ready_attaches_source_limits_for_retry() -> None:
    fastpath = FakeFastPathClient()
    snapshot_name = build_public_snapshot_name(SNAPSHOT_ID)
    fastpath.get_by_name[("tenant-a", snapshot_name)] = _Response(
        _Info(
            pb2.SNAPSHOT_PHASE_SUCCEEDED,
            manifest_ref="s3://bucket/manifests/abc.json",
            template_name=snapshot_name,
        )
    )
    fastpath.sandbox_limits = ("2", "1Gi")
    runtime, _, _ = _runtime(fastpath=fastpath)

    status = runtime.inspect_snapshot(
        SNAPSHOT_ID, namespace="tenant-a", source_sandbox_id=SANDBOX_ID
    )

    assert status.state == SnapshotState.READY
    assert status.resource_limits == {"cpu": "2", "memory": "1Gi"}


def test_inspect_in_progress_does_not_read_source_limits() -> None:
    fastpath = FakeFastPathClient()
    snapshot_name = build_public_snapshot_name(SNAPSHOT_ID)
    fastpath.get_by_name[("tenant-a", snapshot_name)] = _Response(
        _Info(pb2.SNAPSHOT_PHASE_PENDING)
    )
    fastpath.sandbox_limits = ("2", "1Gi")
    runtime, _, _ = _runtime(fastpath=fastpath)

    status = runtime.inspect_snapshot(
        SNAPSHOT_ID, namespace="tenant-a", source_sandbox_id=SANDBOX_ID
    )

    assert status.state == SnapshotState.CREATING
    assert status.resource_limits is None
    assert fastpath.get_sandbox_calls == []


def _ready_record(snap_id: str, namespace: str, image: str, reason: str) -> SnapshotRecord:
    now = datetime.now(timezone.utc)
    return SnapshotRecord(
        id=snap_id,
        source_sandbox_id=SANDBOX_ID,
        namespace=namespace,
        restore_config=SnapshotRestoreConfig(image=image, backend="fsb"),
        status=SnapshotStatusRecord(state=SnapshotState.READY, reason=reason, last_transition_at=now),
        created_at=now,
        updated_at=now,
    )


def test_publishing_local_consumable_create_and_inspect() -> None:
    manifest_ref = "oci://registry.example.com/sandbox/snapshots@sha256:local123"
    fastpath = FakeFastPathClient()
    fastpath.sandbox_limits = ("2", "1Gi")
    fastpath.create_response = _Response(
        _Info(pb2.SNAPSHOT_PHASE_PUBLISHING, manifest_ref=manifest_ref, mode=pb2.SNAPSHOT_MODE_FULL, local_consumable=True)
    )
    k8s = WatchRecordingK8sClient()
    k8s.sandbox_crs[("tenant-a", SANDBOX_ID)] = _sandbox_cr(
        "oci://registry.example.com/tpl@sha256:1",
        resources={"limits": {"cpu": "2", "memory": "1Gi"}},
    )
    runtime, _, _ = _runtime(fastpath=fastpath, k8s=k8s)

    created = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID, namespace="tenant-a")
    assert (created.state, created.reason, created.image, created.mode) == (
        SnapshotState.READY, SNAPSHOT_PUBLISHING_REASON, manifest_ref, "full"
    )
    assert created.resource_limits == {"cpu": "2", "memory": "1Gi"}
    assert fastpath.get_sandbox_calls == []

    snap_name = build_public_snapshot_name(SNAPSHOT_ID)
    fastpath.get_by_name[("tenant-a", snap_name)] = _Response(
        _Info(pb2.SNAPSHOT_PHASE_PUBLISHING, manifest_ref=manifest_ref, local_consumable=True)
    )
    inspected = runtime.inspect_snapshot(SNAPSHOT_ID, namespace="tenant-a", source_sandbox_id=SANDBOX_ID)
    assert (inspected.state, inspected.reason, inspected.image) == (
        SnapshotState.READY, SNAPSHOT_PUBLISHING_REASON, manifest_ref
    )
    assert inspected.resource_limits == {"cpu": "2", "memory": "1Gi"}

    # Missing consumable image stays CREATING; sync SUCCEEDED returns READY directly.
    fastpath.get_by_name[("default", snap_name)] = _Response(
        _Info(pb2.SNAPSHOT_PHASE_PUBLISHING, manifest_ref="", local_consumable=True)
    )
    assert runtime.inspect_snapshot(SNAPSHOT_ID).state == SnapshotState.CREATING

    fastpath.create_response = _Response(
        _Info(pb2.SNAPSHOT_PHASE_SUCCEEDED, manifest_ref="s3://b/m.json", template_name=snap_name)
    )
    succeeded = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID, namespace="default")
    assert (succeeded.state, succeeded.reason, succeeded.image) == (
        SnapshotState.READY, "snapshot_runtime_ready", snap_name
    )


@pytest.mark.parametrize(
    "source_limits",
    [None, {"cpu": "2", "memory": "1Gi"}],
    ids=["pool-defaults", "overrides"],
)
def test_service_publishing_create_watch_and_failure_convergence(tmp_path, source_limits) -> None:
    manifest_ref = "oci://registry.example.com/sandbox/snapshots@sha256:local789"
    fastpath = FakeFastPathClient()
    fastpath.create_response = _Response(
        _Info(pb2.SNAPSHOT_PHASE_PUBLISHING, manifest_ref=manifest_ref, mode=pb2.SNAPSHOT_MODE_FULL, local_consumable=True)
    )
    k8s = WatchRecordingK8sClient()
    k8s.sandbox_crs[("default", SANDBOX_ID)] = _sandbox_cr("oci://registry.example.com/tpl@sha256:1")
    if source_limits is not None:
        k8s.sandbox_crs[("default", SANDBOX_ID)]["spec"]["resources"] = {"limits": source_limits}
    runtime, _, _ = _runtime(fastpath=fastpath, k8s=k8s)
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    service = PersistedSnapshotService(repo, _RunningSandboxService(), snapshot_runtime=runtime)
    service.start_background_sync()
    try:
        created = service.create_snapshot(SANDBOX_ID, CreateSnapshotRequest(name="fast-local"))
        assert (created.status.state, created.status.reason) == (SnapshotState.READY.value, SNAPSHOT_PUBLISHING_REASON)
        persisted = repo.get(created.id)
        assert persisted is not None and persisted.restore_config.image == manifest_ref and persisted.restore_config.backend == "fsb"
        assert persisted.restore_config.limits == source_limits
        assert persisted.restore_config.create_source is not None
        assert persisted.restore_config.create_source.uid == SANDBOX_UID

        snap_name = build_public_snapshot_name(created.id)
        # A late limits lookup can observe a replacement sandbox with the same name.
        fastpath.sandbox_limits = ("4", "8Gi")
        fastpath.get_by_name[("default", snap_name)] = _Response(
            _Info(pb2.SNAPSHOT_PHASE_PUBLISHING, manifest_ref=manifest_ref, local_consumable=True)
        )
        assert service.get_snapshot(created.id).status.reason == SNAPSHOT_PUBLISHING_REASON

        fastpath.get_by_name[("default", snap_name)] = _Response(_Info(pb2.SNAPSHOT_PHASE_SUCCEEDED, manifest_ref=manifest_ref))
        k8s.watch_handlers[0]("MODIFIED", {"metadata": {"name": snap_name, "namespace": "default", "labels": {SNAPSHOT_ID_LABEL_KEY: created.id}}})
        converged = repo.get(created.id)
        assert converged is not None and converged.status.reason == "snapshot_runtime_ready"
        assert converged.restore_config.limits == source_limits
        assert converged.restore_config.create_source is None

        failed_created = service.create_snapshot(SANDBOX_ID, CreateSnapshotRequest(name="fast-fail"))
        fastpath.get_by_name[("default", build_public_snapshot_name(failed_created.id))] = _Response(
            _Info(pb2.SNAPSHOT_PHASE_FAILED, message="registry push failed")
        )
        assert service.get_snapshot(failed_created.id).status.state == SnapshotState.FAILED.value
    finally:
        service.close()


def test_sync_create_rejects_unconfirmed_rootfs_only_mode(tmp_path) -> None:
    fastpath = FakeFastPathClient()
    fastpath.create_response = _Response(
        _Info(pb2.SNAPSHOT_PHASE_PUBLISHING, manifest_ref="oci://reg/snap@sha256:1", mode=pb2.SNAPSHOT_MODE_UNSPECIFIED, local_consumable=True)
    )
    k8s = WatchRecordingK8sClient()
    k8s.sandbox_crs[("default", SANDBOX_ID)] = _sandbox_cr("oci://reg/tpl@sha256:1")
    runtime, _, _ = _runtime(fastpath=fastpath, k8s=k8s)
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    service = PersistedSnapshotService(repo, _RunningSandboxService(), snapshot_runtime=runtime)
    try:
        with pytest.raises(HTTPException) as exc_info:
            service.create_snapshot(SANDBOX_ID, CreateSnapshotRequest(name="rootfs", mode="rootfsOnly"))
        assert exc_info.value.status_code == 500 and "snapshot_mode_unconfirmed" in exc_info.value.detail["message"]
        assert len(fastpath.deleted) == 1 and repo.list(SnapshotListQuery()).items == []
    finally:
        service.close()


def test_startup_watch_discovery_and_recovery_cover_publishing_rows(tmp_path) -> None:
    manifest_ref = "oci://reg/snap@sha256:recover"
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    pub_ok = "aaaaaaaa-1111-4222-8333-444444444444"
    pub_fail = "bbbbbbbb-1111-4222-8333-444444444444"
    final_id = "cccccccc-1111-4222-8333-444444444444"
    repo.create(_ready_record(pub_ok, "tenant-pub", manifest_ref, SNAPSHOT_PUBLISHING_REASON))
    repo.create(_ready_record(pub_fail, "tenant-fail", manifest_ref, SNAPSHOT_PUBLISHING_REASON))
    repo.create(_ready_record(final_id, "tenant-final", manifest_ref, "snapshot_runtime_ready"))

    fastpath = FakeFastPathClient()
    fastpath.get_by_name[("tenant-pub", build_public_snapshot_name(pub_ok))] = _Response(_Info(pb2.SNAPSHOT_PHASE_SUCCEEDED, manifest_ref=manifest_ref))
    fastpath.get_by_name[("tenant-fail", build_public_snapshot_name(pub_fail))] = _Response(_Info(pb2.SNAPSHOT_PHASE_FAILED, message="upload lost"))
    k8s = WatchRecordingK8sClient()
    runtime, _, _ = _runtime(fastpath=fastpath, k8s=k8s)
    service = PersistedSnapshotService(repo, _RunningSandboxService(), snapshot_runtime=runtime, recover_unfinished_snapshots=False)
    try:
        service.start_background_sync()
        watched = {ns for _, _, ns, _ in k8s.watch_calls}
        assert {"tenant-pub", "tenant-fail"} <= watched and "tenant-final" not in watched

        service.recover_unfinished_snapshots()
        ok_row, fail_row, final_row = repo.get(pub_ok), repo.get(pub_fail), repo.get(final_id)
        assert ok_row is not None and ok_row.status.reason == "snapshot_runtime_ready"
        assert fail_row is not None and fail_row.status.state == SnapshotState.FAILED
        assert final_row is not None and final_row.status.reason == "snapshot_runtime_ready"
    finally:
        service.close()


def test_stale_publishing_observation_cannot_overwrite_finalized_ready(tmp_path) -> None:
    manifest_ref = "oci://reg/snap@sha256:cas"
    snap_id = "dddddddd-1111-4222-8333-444444444444"
    publishing = _ready_record(snap_id, "default", manifest_ref, SNAPSHOT_PUBLISHING_REASON)

    class _RacyRepo(SQLiteSnapshotRepository):
        raced = False

        def update_if_state(self, record, expected_state, *, expected_reason=None) -> bool:
            if not self.raced:
                self.raced = True
                assert super().update_if_state(
                    _ready_record(snap_id, "default", manifest_ref, "snapshot_runtime_ready"),
                    SnapshotState.READY,
                    expected_reason=SNAPSHOT_PUBLISHING_REASON,
                )
            return super().update_if_state(record, expected_state, expected_reason=expected_reason)

    repo = _RacyRepo(tmp_path / "snapshots.db")
    repo.create(publishing)
    runtime, _, _ = _runtime()
    service = PersistedSnapshotService(repo, _RunningSandboxService(), snapshot_runtime=runtime, recover_unfinished_snapshots=False)
    try:
        service._complete_snapshot(
            publishing,
            SnapshotRuntimeStatus(state=SnapshotState.FAILED, reason="snapshot_runtime_failed", backend="fsb"),
        )
        row = repo.get(snap_id)
        assert row is not None and row.status.state == SnapshotState.READY and row.status.reason == "snapshot_runtime_ready"
    finally:
        service.close()


def test_sync_rootfs_only_ready_handles_transient_limit_read_failure() -> None:
    snap_name = build_public_snapshot_name(SNAPSHOT_ID)
    fastpath = FakeFastPathClient()
    fastpath.create_response = _Response(
        _Info(pb2.SNAPSHOT_PHASE_SUCCEEDED, template_name=snap_name, mode=pb2.SNAPSHOT_MODE_ROOTFS_ONLY)
    )
    fastpath.get_sandbox_error = FastPathError("UNAVAILABLE", "transient")
    k8s = WatchRecordingK8sClient()
    runtime, _, _ = _runtime(fastpath=fastpath, k8s=k8s)

    # Without CR limits, transient GetSandbox failure falls back to CREATING for inspect retry.
    deferred = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID, mode="rootfsOnly")
    assert deferred.state == SnapshotState.CREATING

    # When CR carries spec.resources.limits, immediate READY backfills from the CR.
    k8s.sandbox_crs[("default", SANDBOX_ID)] = _sandbox_cr(
        "alpine:3.19", resources={"limits": {"cpu": "2", "memory": "1Gi"}}
    )
    immediate = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID, mode="rootfsOnly")
    assert immediate.state == SnapshotState.READY
    assert immediate.resource_limits == {"cpu": "2", "memory": "1Gi"}


def test_sync_failed_response_cleans_up_or_falls_back_to_persisted_row() -> None:
    fastpath = FakeFastPathClient()
    fastpath.create_response = _Response(_Info(pb2.SNAPSHOT_PHASE_FAILED, message="pack failed"))
    runtime, _, _ = _runtime(fastpath=fastpath)

    failed = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID, namespace="tenant-a")
    assert failed.state == SnapshotState.FAILED and "pack failed" in (failed.message or "")
    assert fastpath.deleted == [("tenant-a", build_public_snapshot_name(SNAPSHOT_ID))]

    # If cleanup fails, fall back to CREATING so the service persists a deletable row.
    fastpath.delete_error = FastPathError("UNAVAILABLE", "delete failed")
    fallback = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID, namespace="tenant-a")
    assert fallback.state == SnapshotState.CREATING and fallback.reason == "snapshot_runtime_submitted"


def test_rootfs_only_snapshot_requires_uid_and_fences_recreated_sandbox(
    snapshot_stack: _SnapshotStack,
) -> None:
    service, repo, fastpath, k8s = snapshot_stack
    source = ("default", SANDBOX_ID)

    # Missing UID fails before calling FastPath.
    k8s.sandbox_crs[source] = {"spec": {"image": "oci://reg.example.com/tpl@sha256:a"}}
    with pytest.raises(HTTPException) as missing_uid:
        service.create_snapshot(
            SANDBOX_ID, CreateSnapshotRequest.model_validate({"mode": "rootfsOnly"})
        )
    assert missing_uid.value.status_code == 500
    assert "UID could not be read" in cast(dict[str, str], missing_uid.value.detail)["message"]
    assert fastpath.create_requests == []
    assert repo.list(SnapshotListQuery()).total_items == 0

    # Stale source CR UID for a recreated sandbox is rejected via expected_uid.
    k8s.sandbox_crs[source] = _sandbox_cr(
        "oci://reg.example.com/tpl@sha256:a", uid="stale-uid", poolRef="pool-old"
    )
    with pytest.raises(HTTPException) as uid_mismatch:
        service.create_snapshot(
            SANDBOX_ID, CreateSnapshotRequest.model_validate({"mode": "rootfsOnly"})
        )
    assert uid_mismatch.value.status_code == 500
    assert "Sandbox UID changed" in cast(dict[str, str], uid_mismatch.value.detail)["message"]
    assert fastpath.create_requests == []
    assert repo.list(SnapshotListQuery()).total_items == 0


@pytest.mark.parametrize("is_oci", [True, False], ids=["oci", "native-s3"])
@pytest.mark.parametrize("mode", [None, "rootfsOnly"], ids=["full", "rootfsOnly"])
def test_service_persists_full_artifact_metadata_across_publishing_and_succeeded(
    tmp_path: Path,
    is_oci: bool,
    mode: Literal["full", "rootfsOnly"] | None,
) -> None:
    digest = "e" * 64
    fsb_snap_id = "fsb-pair-9999"
    manifest_ref = (
        f"oci://registry.example.com/sandbox/snapshots@sha256:{digest}"
        if is_oci
        else "s3://snapshots-bucket/manifests/snap-9999.json"
    )
    source_image = (
        "oci://registry.example.com/templates/base@sha256:" + "1" * 64
        if is_oci
        else "alpine:3.19"
    )
    pb_mode = pb2.SNAPSHOT_MODE_ROOTFS_ONLY if mode == "rootfsOnly" else pb2.SNAPSHOT_MODE_FULL

    fastpath = FakeFastPathClient()
    fastpath.sandbox_limits = ("2", "4Gi")
    k8s = WatchRecordingK8sClient()
    k8s.sandbox_crs[("default", SANDBOX_ID)] = _sandbox_cr(
        source_image,
        poolRef="pool-prod",
        resources={"limits": {"cpu": "2", "memory": "4Gi"}},
    )
    runtime, _, _ = _runtime(fastpath=fastpath, k8s=k8s)
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    service = PersistedSnapshotService(repo, _RunningSandboxService(), snapshot_runtime=runtime)
    service.start_background_sync()
    try:
        created = service.create_snapshot(SANDBOX_ID, CreateSnapshotRequest(name="meta", mode=mode))
        snap_name = build_public_snapshot_name(created.id)
        expected_image = manifest_ref if is_oci else snap_name

        # Initial CREATING row already captures pool_ref and expected_uid source binding.
        creating_row = repo.get(created.id)
        assert creating_row is not None
        assert creating_row.status.state == SnapshotState.CREATING
        assert creating_row.restore_config.pool_ref == "pool-prod"
        assert creating_row.restore_config.limits == {"cpu": "2", "memory": "4Gi"}
        assert creating_row.restore_config.create_source is not None
        assert creating_row.restore_config.create_source.uid == SANDBOX_UID

        # Replace source sandbox under the same name with a different pool/limits;
        # later transitions must keep the original pool_ref and limits.
        fastpath.sandbox_uid = "replacement-uid"
        fastpath.sandbox_limits = ("8", "16Gi")
        k8s.sandbox_crs[("default", SANDBOX_ID)] = _sandbox_cr(
            source_image,
            uid="replacement-uid",
            poolRef="pool-other",
            resources={"limits": {"cpu": "8", "memory": "16Gi"}},
        )

        # Converge to Publishing (local_consumable=True): durable artifact identity is persisted.
        fastpath.get_by_name[("default", snap_name)] = _Response(
            _Info(
                pb2.SNAPSHOT_PHASE_PUBLISHING,
                manifest_ref=manifest_ref,
                template_name="" if is_oci else snap_name,
                mode=pb_mode,
                local_consumable=True,
                artifact_digest=digest,
                snapshot_id=fsb_snap_id,
            )
        )
        assert service.get_snapshot(created.id).status.reason == SNAPSHOT_PUBLISHING_REASON
        publishing_row = repo.get(created.id)
        assert publishing_row is not None
        assert publishing_row.restore_config.image == expected_image
        assert publishing_row.restore_config.manifest_ref == manifest_ref
        assert publishing_row.restore_config.artifact_digest == digest
        assert publishing_row.restore_config.fsb_snapshot_id == fsb_snap_id
        assert publishing_row.restore_config.pool_ref == "pool-prod"
        assert publishing_row.restore_config.limits == {"cpu": "2", "memory": "4Gi"}

        # Converge to Succeeded: all metadata stays intact and create_source is cleared.
        fastpath.get_by_name[("default", snap_name)] = _Response(
            _Info(
                pb2.SNAPSHOT_PHASE_SUCCEEDED,
                manifest_ref=manifest_ref,
                template_name="" if is_oci else snap_name,
                mode=pb_mode,
                artifact_digest=digest,
                snapshot_id=fsb_snap_id,
            )
        )
        k8s.watch_handlers[0](
            "MODIFIED",
            {
                "metadata": {
                    "name": snap_name,
                    "namespace": "default",
                    "labels": {SNAPSHOT_ID_LABEL_KEY: created.id},
                }
            },
        )
        ready_row = repo.get(created.id)
        assert ready_row is not None
        assert ready_row.status.state == SnapshotState.READY
        assert ready_row.status.reason == "snapshot_runtime_ready"
        assert ready_row.restore_config.image == expected_image
        assert ready_row.restore_config.manifest_ref == manifest_ref
        assert ready_row.restore_config.artifact_digest == digest
        assert ready_row.restore_config.fsb_snapshot_id == fsb_snap_id
        assert ready_row.restore_config.pool_ref == "pool-prod"
        assert ready_row.restore_config.limits == {"cpu": "2", "memory": "4Gi"}
        assert ready_row.restore_config.create_source is None
    finally:
        service.close()


def test_rootfs_only_backfills_limits_on_convergence_with_bound_create_source(
    snapshot_stack: _SnapshotStack,
) -> None:
    service, repo, fastpath, k8s = snapshot_stack
    digest = "f" * 64
    manifest_ref = f"oci://registry.example.com/sandbox/snapshots@sha256:{digest}"
    k8s.sandbox_crs[("default", SANDBOX_ID)] = _sandbox_cr(
        "oci://registry.example.com/templates/base@sha256:" + "2" * 64,
        poolRef="pool-aware",
    )
    # Simulate transient GetSandbox failure after CreateSandboxSnapshot submission.
    fastpath.get_sandbox_error_after_submit = FastPathError("UNAVAILABLE", "transient")

    created = service.create_snapshot(
        SANDBOX_ID, CreateSnapshotRequest.model_validate({"mode": "rootfsOnly"})
    )
    creating_row = repo.get(created.id)
    assert creating_row is not None
    assert creating_row.restore_config.limits is None
    assert creating_row.restore_config.create_source is not None
    assert creating_row.restore_config.pool_ref == "pool-aware"

    fastpath.get_sandbox_error_after_submit = None
    fastpath.sandbox_limits = ("1", "2Gi")
    snap_name = build_public_snapshot_name(created.id)
    fastpath.get_by_name[("default", snap_name)] = _Response(
        _Info(
            pb2.SNAPSHOT_PHASE_SUCCEEDED,
            manifest_ref=manifest_ref,
            mode=pb2.SNAPSHOT_MODE_ROOTFS_ONLY,
            artifact_digest=digest,
            snapshot_id="fsb-pair-backfill",
        )
    )

    assert service.get_snapshot(created.id).status.state == SnapshotState.READY.value
    ready_row = repo.get(created.id)
    assert ready_row is not None
    assert ready_row.restore_config.limits == {"cpu": "1", "memory": "2Gi"}
    assert ready_row.restore_config.pool_ref == "pool-aware"
    assert ready_row.restore_config.manifest_ref == manifest_ref
    assert ready_row.restore_config.artifact_digest == digest
    assert ready_row.restore_config.fsb_snapshot_id == "fsb-pair-backfill"
    assert fastpath.retired_crs == [("default", snap_name)]


def test_snapshot_cr_24h_ttl_retirement_and_manifest_delete_conflicts(
    tmp_path: Path,
) -> None:
    digest = "c" * 64
    fsb_snap_id = "fsb-pair-42"
    manifest_ref = f"oci://registry.example.com/sandbox/snapshots@sha256:{digest}"
    fastpath = FakeFastPathClient()
    k8s = WatchRecordingK8sClient()
    k8s.sandbox_crs[("default", SANDBOX_ID)] = _sandbox_cr(
        "oci://registry.example.com/templates/base@sha256:" + "3" * 64,
        poolRef="pool-oci",
        resources={"limits": {"cpu": "1", "memory": "2Gi"}},
    )
    runtime, _, _ = _runtime(fastpath=fastpath, k8s=k8s)
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    service = PersistedSnapshotService(repo, _RunningSandboxService(), snapshot_runtime=runtime)
    try:
        # 1. Create request always declares the hardcoded 24h CR TTL with delete_manifest_on_ttl=False.
        created = service.create_snapshot(SANDBOX_ID, CreateSnapshotRequest(name="oci-ttl"))
        snap_name = build_public_snapshot_name(created.id)
        sent = fastpath.create_requests[-1]
        assert sent.ttl_seconds_after_finished == SNAPSHOT_CR_TTL_SECONDS_AFTER_FINISHED == 86400
        assert sent.delete_manifest_on_ttl is False

        # 2. Publishing state is not retired early and rejects DELETE with 409 INVALID_STATE.
        fastpath.get_by_name[("default", snap_name)] = _Response(
            _Info(
                pb2.SNAPSHOT_PHASE_PUBLISHING,
                manifest_ref=manifest_ref,
                mode=pb2.SNAPSHOT_MODE_FULL,
                local_consumable=True,
                artifact_digest=digest,
                snapshot_id=fsb_snap_id,
            )
        )
        assert service.get_snapshot(created.id).status.reason == SNAPSHOT_PUBLISHING_REASON
        assert fastpath.retired_crs == []

        with pytest.raises(HTTPException) as pub_del_exc:
            service.delete_snapshot(created.id)
        assert pub_del_exc.value.status_code == 409
        assert pub_del_exc.value.detail["code"] == "SNAPSHOT::INVALID_STATE"
        assert fastpath.deleted_manifests == []

        # 3. Converging to Succeeded immediately retires the SandboxSnapshot CR with retain_artifact=True.
        fastpath.get_by_name[("default", snap_name)] = _Response(
            _Info(
                pb2.SNAPSHOT_PHASE_SUCCEEDED,
                manifest_ref=manifest_ref,
                mode=pb2.SNAPSHOT_MODE_FULL,
                artifact_digest=digest,
                snapshot_id=fsb_snap_id,
            )
        )
        assert service.get_snapshot(created.id).status.reason == "snapshot_runtime_ready"
        assert fastpath.retired_crs == [("default", snap_name)]
        # Simulate CR gone from etcd after retirement.
        fastpath.get_by_name.pop(("default", snap_name), None)

        # 4. In-flight restore holds a lease -> pre-CAS fast-reject returns 409 without flipping DB to DELETING.
        cas_transitions: list[SnapshotState] = []
        orig_update_if_state = repo.update_if_state

        def _spy_update_if_state(record, expected_state, **kwargs):
            cas_transitions.append(record.status.state)
            return orig_update_if_state(record, expected_state, **kwargs)

        repo.update_if_state = _spy_update_if_state  # type: ignore[method-assign]
        try:
            with snapshot_restore_inflight(created.id):
                with pytest.raises(HTTPException) as inflight_exc:
                    service.delete_snapshot(created.id)
            assert inflight_exc.value.status_code == 409
            assert inflight_exc.value.detail["code"] == "SNAPSHOT::DELETE_CONFLICT"
            assert cas_transitions == [], "pre-CAS inflight check must not transiently flip DB to DELETING"
            assert fastpath.deleted_manifests == []

            # Post-CAS race (restore lease acquired concurrently during _mark_snapshot_deleting) rolls back DELETING -> READY.
            entered_post_cas_lease = False

            def _race_update_if_state(record, expected_state, **kwargs):
                nonlocal entered_post_cas_lease
                ok = orig_update_if_state(record, expected_state, **kwargs)
                if ok and record.status.state == SnapshotState.DELETING and not entered_post_cas_lease:
                    entered_post_cas_lease = True
                    lease_cm.__enter__()
                return ok

            lease_cm = snapshot_restore_inflight(created.id)
            repo.update_if_state = _race_update_if_state  # type: ignore[method-assign]
            try:
                with pytest.raises(HTTPException) as post_cas_exc:
                    service.delete_snapshot(created.id)
                assert post_cas_exc.value.status_code == 409
                assert post_cas_exc.value.detail["code"] == "SNAPSHOT::DELETE_CONFLICT"
            finally:
                if entered_post_cas_lease:
                    lease_cm.__exit__(None, None, None)
        finally:
            repo.update_if_state = orig_update_if_state  # type: ignore[method-assign]
        rolled_back = repo.get(created.id)
        assert rolled_back is not None and rolled_back.status.state == SnapshotState.READY

        # 5. Active consumer on FastPath -> DeleteSnapshotManifest FailedPrecondition maps to 409 DELETE_CONFLICT and rolls back.
        fastpath.manifest_delete_error = FastPathFailedPrecondition(
            "FAILED_PRECONDITION",
            f"snapshot manifest is in use: {manifest_ref} still referenced by 1 sandbox(es)",
        )
        with pytest.raises(HTTPException) as in_use_exc:
            service.delete_snapshot(created.id)
        assert in_use_exc.value.status_code == 409
        assert in_use_exc.value.detail["code"] == "SNAPSHOT::DELETE_CONFLICT"
        still_ready = repo.get(created.id)
        assert still_ready is not None and still_ready.status.state == SnapshotState.READY

        # 6. Non-consumer FailedPrecondition (e.g. missing pool registry Secret) raises 500 RuntimeError, not 409.
        fastpath.manifest_delete_error = FastPathFailedPrecondition(
            "FAILED_PRECONDITION",
            "pool or registry credentials not found",
        )
        with pytest.raises(RuntimeError, match="pool or registry credentials not found"):
            service.delete_snapshot(created.id)
        # Recoverable DELETING row succeeds once credentials are restored and consumers are gone.
        assert repo.get(created.id) is not None and repo.get(created.id).status.state == SnapshotState.DELETING

        fastpath.manifest_delete_error = None
        service.recover_unfinished_snapshots()
        assert repo.get(created.id) is None
        assert fastpath.deleted_manifests == [
            ("default", "pool-oci", manifest_ref, fsb_snap_id, digest)
        ]
        assert fastpath.deleted == []
    finally:
        service.close()


def test_legacy_oci_snapshot_without_pool_or_pair_id_skips_early_retirement_and_falls_back_on_delete(
    tmp_path: Path,
) -> None:
    manifest_ref = "oci://registry.example.com/sandbox/snapshots@sha256:" + "d" * 64
    legacy_id = "99999999-1111-4222-8333-444444444444"
    legacy_name = build_public_snapshot_name(legacy_id)
    fastpath = FakeFastPathClient()
    fastpath.get_by_name[("default", legacy_name)] = _Response(
        _Info(pb2.SNAPSHOT_PHASE_SUCCEEDED, manifest_ref=manifest_ref)
    )
    runtime, _, _ = _runtime(fastpath=fastpath)
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    # Pre-#3766 row converging without pool_ref or fsb_snapshot_id.
    repo.create(_ready_record(legacy_id, "default", manifest_ref, SNAPSHOT_PUBLISHING_REASON))
    service = PersistedSnapshotService(
        repo, _RunningSandboxService(), snapshot_runtime=runtime, recover_unfinished_snapshots=False
    )
    try:
        assert service.get_snapshot(legacy_id).status.reason == "snapshot_runtime_ready"
        assert fastpath.retired_crs == []

        service.delete_snapshot(legacy_id)
        assert repo.get(legacy_id) is None
        assert fastpath.deleted_manifests == []
        assert fastpath.deleted == [("default", legacy_name)]
    finally:
        service.close()


def test_retire_cr_edge_cases_and_manifest_delete_generic_errors() -> None:
    digest = "e" * 64
    manifest_ref = f"oci://registry.example.com/sandbox/snapshots@sha256:{digest}"
    fastpath = FakeFastPathClient()
    runtime, _, _ = _runtime(fastpath=fastpath)

    # 1. None restore_config and legacy rootfsOnly missing artifact_digest skip early CR retirement.
    runtime.retire_snapshot_cr(SNAPSHOT_ID, restore_config=None)
    runtime.retire_snapshot_cr(
        SNAPSHOT_ID,
        restore_config=SnapshotRestoreConfig(
            image=manifest_ref,
            backend="fsb",
            manifest_ref=manifest_ref,
            pool_ref="pool-a",
            fsb_snapshot_id="pair-1",
        ),
        mode="rootfsOnly",
    )
    assert fastpath.retired_crs == []

    # 2. Best-effort CR retirement tolerates FastPathNotFound and transient FastPathError without raising.
    complete_cfg = SnapshotRestoreConfig(
        image=manifest_ref,
        backend="fsb",
        manifest_ref=manifest_ref,
        artifact_digest=digest,
        pool_ref="pool-a",
        fsb_snapshot_id="pair-1",
    )
    fastpath.delete_error = FastPathNotFound("NOT_FOUND", "already expired")
    runtime.retire_snapshot_cr(SNAPSHOT_ID, restore_config=complete_cfg, mode="rootfsOnly")
    fastpath.delete_error = FastPathError("UNAVAILABLE", "transient")
    runtime.retire_snapshot_cr(SNAPSHOT_ID, restore_config=complete_cfg, mode="rootfsOnly")
    fastpath.delete_error = None

    # 3. Generic FastPathError on delete_snapshot_manifest raises RuntimeError.
    fastpath.manifest_delete_error = FastPathError("INTERNAL", "registry 502")
    with pytest.raises(RuntimeError, match="registry 502"):
        runtime.delete_snapshot(
            SNAPSHOT_ID,
            image=manifest_ref,
            restore_config=complete_cfg,
        )


def test_old_fastpath_peer_without_manifest_delete_skips_early_cr_retirement_and_falls_back(
    tmp_path: Path,
) -> None:
    digest = "f" * 64
    manifest_ref = f"oci://registry.example.com/sandbox/snapshots@sha256:{digest}"
    fastpath = FakeFastPathClient()
    fastpath.manifest_delete_unimplemented = True
    k8s = WatchRecordingK8sClient()
    k8s.sandbox_crs[("default", SANDBOX_ID)] = _sandbox_cr(
        "oci://registry.example.com/sandbox/templates@sha256:" + "1" * 64,
        poolRef="pool-oci",
    )
    runtime, _, _ = _runtime(fastpath=fastpath, k8s=k8s)
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    service = PersistedSnapshotService(
        repo, _RunningSandboxService(), snapshot_runtime=runtime, recover_unfinished_snapshots=False
    )
    try:
        created = service.create_snapshot(
            SANDBOX_ID, CreateSnapshotRequest(name="rolling-upgrade", mode=None)
        )
        snap_name = build_public_snapshot_name(created.id)
        fastpath.get_by_name[("default", snap_name)] = _Response(
            _Info(
                pb2.SNAPSHOT_PHASE_SUCCEEDED,
                manifest_ref=manifest_ref,
                mode=pb2.SNAPSHOT_MODE_FULL,
                artifact_digest=digest,
                snapshot_id="pair-old-peer",
            )
        )
        # Old FastPath (< #461) would ignore retain_artifact=True and delete OCI manifests;
        # capability probe detects UNIMPLEMENTED and skips early CR retirement.
        assert service.get_snapshot(created.id).status.state == SnapshotState.READY.value
        assert fastpath.retired_crs == []
        assert fastpath.deleted == []

        # Delete falls back cleanly to legacy DeleteSandboxSnapshot(retain_artifact=False).
        service.delete_snapshot(created.id)
        assert repo.get(created.id) is None
        assert fastpath.deleted_manifests == []
        assert fastpath.deleted == [("default", snap_name)]

        # Once FastPath upgrades and the negative cache expires, CR retirement activates.
        fastpath.manifest_delete_unimplemented = False
        runtime._retain_artifact_reprobe_at = 0.0
        created_after = service.create_snapshot(
            SANDBOX_ID, CreateSnapshotRequest(name="post-upgrade", mode=None)
        )
        snap_name_after = build_public_snapshot_name(created_after.id)
        fastpath.get_by_name[("default", snap_name_after)] = _Response(
            _Info(
                pb2.SNAPSHOT_PHASE_SUCCEEDED,
                manifest_ref=manifest_ref,
                mode=pb2.SNAPSHOT_MODE_FULL,
                artifact_digest=digest,
                snapshot_id="pair-new-peer",
            )
        )
        assert service.get_snapshot(created_after.id).status.state == SnapshotState.READY.value
        assert fastpath.retired_crs == [("default", snap_name_after)]
    finally:
        service.close()


def test_create_replay_and_cr_retirement_do_not_recreate_retired_cr(
    tmp_path: Path,
) -> None:
    digest = "a" * 64
    manifest_ref = f"oci://registry.example.com/sandbox/snapshots@sha256:{digest}"
    fastpath = FakeFastPathClient()
    k8s = WatchRecordingK8sClient()
    k8s.sandbox_crs[("default", SANDBOX_ID)] = _sandbox_cr(
        "oci://registry.example.com/sandbox/templates@sha256:" + "2" * 64,
        poolRef="pool-oci",
    )
    runtime, _, _ = _runtime(fastpath=fastpath, k8s=k8s)
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    service = PersistedSnapshotService(
        repo, _RunningSandboxService(), snapshot_runtime=runtime, recover_unfinished_snapshots=False
    )
    try:
        # Subcase A: watch converges & retires CR after recovery observes CREATING, before replay RPC starts.
        created_a = service.create_snapshot(
            SANDBOX_ID, CreateSnapshotRequest(name="race-before-replay", mode=None)
        )
        snap_name_a = build_public_snapshot_name(created_a.id)
        fastpath.get_by_name[("default", snap_name_a)] = _Response(
            _Info(pb2.SNAPSHOT_PHASE_PENDING)
        )
        initial_creates = len(fastpath.create_requests)
        orig_inspect = runtime.inspect_snapshot
        converged_during_observe = False

        def _inspect_then_watch_converges(snapshot_id: str, *args, **kwargs):
            nonlocal converged_during_observe
            observed = orig_inspect(snapshot_id, *args, **kwargs)
            if snapshot_id == created_a.id and not converged_during_observe:
                converged_during_observe = True
                fastpath.get_by_name[("default", snap_name_a)] = _Response(
                    _Info(
                        pb2.SNAPSHOT_PHASE_SUCCEEDED,
                        manifest_ref=manifest_ref,
                        mode=pb2.SNAPSHOT_MODE_FULL,
                        artifact_digest=digest,
                        snapshot_id="pair-race-a",
                    )
                )
                service._on_runtime_change(created_a.id, "default")
            return observed

        runtime.inspect_snapshot = _inspect_then_watch_converges  # type: ignore[method-assign]
        try:
            service.recover_unfinished_snapshots()
        finally:
            runtime.inspect_snapshot = orig_inspect  # type: ignore[method-assign]

        assert repo.get(created_a.id).status.state == SnapshotState.READY
        assert fastpath.retired_crs == [("default", snap_name_a)]
        assert len(fastpath.create_requests) == initial_creates

        # Subcase B: watch converges to READY while replay CreateSandboxSnapshot RPC is mid-flight.
        created_b = service.create_snapshot(
            SANDBOX_ID, CreateSnapshotRequest(name="race-mid-replay", mode=None)
        )
        snap_name_b = build_public_snapshot_name(created_b.id)
        fastpath.get_by_name[("default", snap_name_b)] = _Response(
            _Info(pb2.SNAPSHOT_PHASE_PENDING)
        )
        orig_create_rpc = fastpath.create_sandbox_snapshot
        retired_while_rpc_inflight: list[tuple[str, str]] = []

        def _create_with_concurrent_watch_convergence(request):
            result = orig_create_rpc(request)
            if request.request_id == snap_name_b:
                fastpath.get_by_name[("default", snap_name_b)] = _Response(
                    _Info(
                        pb2.SNAPSHOT_PHASE_SUCCEEDED,
                        manifest_ref=manifest_ref,
                        mode=pb2.SNAPSHOT_MODE_FULL,
                        artifact_digest=digest,
                        snapshot_id="pair-race-b",
                    )
                )
                service._on_runtime_change(created_b.id, "default")
                retired_while_rpc_inflight.extend(fastpath.retired_crs)
            return result

        fastpath.create_sandbox_snapshot = _create_with_concurrent_watch_convergence  # type: ignore[method-assign]
        try:
            service.recover_unfinished_snapshots()
        finally:
            fastpath.create_sandbox_snapshot = orig_create_rpc  # type: ignore[method-assign]

        assert ("default", snap_name_b) not in retired_while_rpc_inflight
        assert fastpath.retired_crs == [
            ("default", snap_name_a),
            ("default", snap_name_b),
        ]
    finally:
        service.close()


def test_background_deleting_recovery_respects_active_http_delete_rollback_and_restore_leases(
    tmp_path: Path,
) -> None:
    digest = "c" * 64
    manifest_ref = f"oci://registry.example.com/sandbox/snapshots@sha256:{digest}"
    fsb_snap_id = "pair-del-race"
    fastpath = FakeFastPathClient()
    k8s = WatchRecordingK8sClient()
    k8s.sandbox_crs[("default", SANDBOX_ID)] = _sandbox_cr(
        "oci://registry.example.com/sandbox/templates@sha256:" + "3" * 64,
        poolRef="pool-oci",
    )
    runtime, _, _ = _runtime(fastpath=fastpath, k8s=k8s)
    repo = SQLiteSnapshotRepository(tmp_path / "snapshots.db")
    service = PersistedSnapshotService(
        repo, _RunningSandboxService(), snapshot_runtime=runtime, recover_unfinished_snapshots=False
    )
    try:
        created = service.create_snapshot(
            SANDBOX_ID, CreateSnapshotRequest(name="delete-race", mode=None)
        )
        snap_name = build_public_snapshot_name(created.id)
        fastpath.get_by_name[("default", snap_name)] = _Response(
            _Info(
                pb2.SNAPSHOT_PHASE_SUCCEEDED,
                manifest_ref=manifest_ref,
                mode=pb2.SNAPSHOT_MODE_FULL,
                artifact_digest=digest,
                snapshot_id=fsb_snap_id,
            )
        )
        assert service.get_snapshot(created.id).status.state == SnapshotState.READY.value
        fastpath.get_by_name.pop(("default", snap_name), None)

        # Subcase A: background recovery runs inside the post-CAS DELETING window of an HTTP delete
        # that hits an active restore lease and rolls back DELETING -> READY.
        orig_update_if_state = repo.update_if_state
        lease_cm = snapshot_restore_inflight(created.id)
        entered_lease = False

        def _hook_deleting_transition(record, expected_state, **kwargs):
            nonlocal entered_lease
            ok = orig_update_if_state(record, expected_state, **kwargs)
            if ok and record.status.state == SnapshotState.DELETING and not entered_lease:
                entered_lease = True
                lease_cm.__enter__()
                service.recover_unfinished_snapshots()
            return ok

        repo.update_if_state = _hook_deleting_transition  # type: ignore[method-assign]
        try:
            with pytest.raises(HTTPException) as conflict_exc:
                service.delete_snapshot(created.id)
            assert conflict_exc.value.status_code == 409
            assert conflict_exc.value.detail["code"] == "SNAPSHOT::DELETE_CONFLICT"
        finally:
            if entered_lease:
                lease_cm.__exit__(None, None, None)
            repo.update_if_state = orig_update_if_state  # type: ignore[method-assign]

        still_ready = repo.get(created.id)
        assert still_ready is not None and still_ready.status.state == SnapshotState.READY
        assert fastpath.deleted_manifests == []

        # Subcase B: orphaned DELETING row waits for in-flight restore lease before deleting manifest.
        fastpath.manifest_delete_error = FastPathError("UNAVAILABLE", "transient registry outage")
        with pytest.raises(RuntimeError, match="transient registry outage"):
            service.delete_snapshot(created.id)
        fastpath.manifest_delete_error = None
        assert repo.get(created.id).status.state == SnapshotState.DELETING

        with snapshot_restore_inflight(created.id):
            service.recover_unfinished_snapshots()
            assert repo.get(created.id) is not None
            assert fastpath.deleted_manifests == []

        service.recover_unfinished_snapshots()
        assert repo.get(created.id) is None
        assert fastpath.deleted_manifests == [
            ("default", "pool-oci", manifest_ref, fsb_snap_id, digest)
        ]
    finally:
        service.close()
