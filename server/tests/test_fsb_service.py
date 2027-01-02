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

"""HTTP-to-gRPC integration tests for the fsb runtime."""

import base64
import hashlib
from concurrent import futures
from copy import deepcopy
from datetime import datetime, timedelta, timezone
from logging.handlers import BufferingHandler
import asyncio
import json
import logging
import threading
from types import SimpleNamespace
from unittest.mock import Mock, patch

import anyio.to_thread
import grpc
import httpx
import pytest
from fastapi import FastAPI, HTTPException
from fastapi.testclient import TestClient
from kubernetes.client import ApiException, CustomObjectsApi, V1APIResource, V1APIResourceList

from opensandbox_server.api import diagnostics, lifecycle, network_policy
from opensandbox_server.api.schema import Endpoint, RenewSandboxExpirationRequest
from opensandbox_server.config import (
    AppConfig,
    EGRESS_MODE_DNS_NFT,
    EgressConfig,
    EgressUpstreamProxyConfig,
    ExecdConfig,
    IngressConfig,
    KubernetesRuntimeConfig,
    RuntimeConfig,
    ServerConfig,
)
from opensandbox_server.integrations.idle_pause.inventory import FastSandboxInventory
from opensandbox_server.middleware.request_id import RequestIdMiddleware
from opensandbox_server.repositories.snapshots.sqlite import SQLiteSnapshotRepository
from opensandbox_server.services.snapshot_models import (
    SnapshotRecord,
    SnapshotRestoreConfig,
    SnapshotState,
    SnapshotStatusRecord,
)
from opensandbox_server.services.snapshot_service import PersistedSnapshotService
from opensandbox_server.services.constants import OPEN_SANDBOX_EXECD_ACCESS_TOKEN_HEADER, SandboxErrorCodes
from opensandbox_server.services.execd_auth import ExecdTokenManager
from opensandbox_server.services.fast_sandbox import create_mapping
from opensandbox_server.services.fast_sandbox.fastpath_client import (
    FastPathClient,
    FastPathNotFound,
    FastPathResourceExhausted,
    FastPathUnavailable,
)
from opensandbox_server.services.composite_service import CompositeSandboxService
from opensandbox_server.services.factory import create_sandbox_service
from opensandbox_server.services.fast_sandbox.service import FastSandboxService
from opensandbox_server.services.k8s.client import K8sClient
from opensandbox_server.services.k8s.informer import WorkloadInformer
from opensandbox_server.services.k8s.kubernetes_service import KubernetesSandboxService
from opensandbox_server.services.fast_sandbox.cr_mapping import METADATA_PREFIX
from opensandbox_server.services.fast_sandbox.generated import fastpath_pb2 as pb2
from opensandbox_server.services.fast_sandbox.generated import fastpath_pb2_grpc as pb2_grpc
from opensandbox_server.tenants.context import get_current_tenant, set_current_tenant
from opensandbox_server.tenants.models import TenantEntry


_DEFAULT_POOL = ("ns-1", "default-pool")


def _pool_cr(
    *,
    resource_aware: bool = False,
    cpu: str | int = "500m",
    memory: str | int = "512Mi",
    handlers=("egress",),
) -> dict:
    """A default-pool SandboxPool CR in the shape fast-sandbox validates."""
    profile: dict = {"cpu": cpu, "memory": memory, "pids": 128}
    if resource_aware:
        profile["mode"] = "ResourceAware"
        profile["overcommitRatio"] = {"cpu": "2", "memory": "2"}
    return {
        "apiVersion": "sandbox.fast.io/v1alpha2",
        "kind": "SandboxPool",
        "metadata": {
            "name": "default-pool",
            "namespace": "ns-1",
            "uid": "pool-uid",
            "resourceVersion": "1",
        },
        "spec": {
            "actionHandlers": [{"name": name, "targetHTTPPort": 18080} for name in handlers],
            "sandboxResources": profile,
        },
    }


class _FakeFastPathService(pb2_grpc.FastPathServiceServicer):
    def __init__(self):
        self.sandboxes: dict[tuple[str, str], tuple[str, int]] = {}
        self.crs: dict[tuple[str, str], dict] = {}
        # SandboxPool CRs the mocked Kubernetes API serves to the server.
        self.pools: dict[tuple[str, str], dict] = {_DEFAULT_POOL: _pool_cr()}
        self.get_pool_calls = 0
        self.last_create: pb2.CreateSandboxRequest | None = None
        self.last_get: pb2.GetSandboxRequest | None = None
        self.last_update: pb2.UpdateSandboxRequest | None = None
        self.last_delete: pb2.DeleteRequest | None = None
        self.abort_update_with: grpc.StatusCode | None = None
        self.abort_create_with: grpc.StatusCode | None = None
        self.reject_create_with: grpc.StatusCode | None = None
        self.reject_create_message: str = "scripted rejection before persistence"
        self.abort_pause_with: grpc.StatusCode | None = None
        self.abort_resume_with: grpc.StatusCode | None = None
        self.abort_resume_message: str = "scripted resume failure"
        self.resume_expires_at_unix_seconds = 0
        self.pause_requests: list[pb2.PauseSandboxRequest] = []
        self.resume_requests: list[pb2.ResumeSandboxRequest] = []
        self.create_pending = False
        self.create_time_remaining: float | None = None
        self.diagnostic_runtime_state = pb2.RUNTIME_STATE_READY
        self.rootfs_request: pb2.CreateRootfsSandboxRequest | None = None
        self.get_error_by_namespace: dict[str, grpc.StatusCode] = {}
        # Per-sandbox recorded policy state, simulating the egress-held
        # /policy/{uid} surface: seeded at create from the egress binding
        # input (default deny), mutated by the relay, DELETE lands a
        # default-deny tombstone at the successor revision.
        self.policy_records: dict[str, dict] = {}
        self.last_relay: pb2.InvokeHandlerActionRequest | None = None
        self.relay_history: list[pb2.InvokeHandlerActionRequest] = []
        self.support_policy_patch = True
        self.drop_annotations = False

    @property
    def pool_is_resource_aware(self) -> bool:
        """Mode of the default pool's SandboxPool CR. The server reads the mode
        from the CR, so the fake answers GetPool and CreateRootfsSandbox from
        the same state."""
        profile = self.pools[_DEFAULT_POOL]["spec"]["sandboxResources"]
        return profile.get("mode") == "ResourceAware"

    @pool_is_resource_aware.setter
    def pool_is_resource_aware(self, value: bool) -> None:
        profile = self.pools[_DEFAULT_POOL]["spec"]["sandboxResources"]
        profile.pop("mode", None)
        profile.pop("overcommitRatio", None)
        if value:
            profile["mode"] = "ResourceAware"
            profile["overcommitRatio"] = {"cpu": "2", "memory": "2"}

    @staticmethod
    def _info(name: str, uid: str, namespace: str = "ns-1") -> pb2.SandboxInfo:
        return pb2.SandboxInfo(
            identity=pb2.SandboxIdentity(uid=uid, name=name, namespace=namespace),
            applied_generation=1,
            runtime=pb2.RuntimeInfo(state=pb2.RUNTIME_STATE_READY),
            data_plane=pb2.DataPlaneInfo(state=pb2.DATA_PLANE_STATE_READY),
            ready=True,
        )

    def CreateRootfsSandbox(self, request, context):
        if getattr(self, "rootfs_rpc_unavailable", False):
            context.abort(grpc.StatusCode.UNIMPLEMENTED, "unknown method")
        if (
            getattr(self, "reject_rootfs_artifact_source", False)
            and request.WhichOneof("source") == "artifact"
        ):
            self.rejected_artifact_request = request
            context.abort(
                grpc.StatusCode.INVALID_ARGUMENT,
                "snapshot_name or template_name required",
            )
        if not self.pool_is_resource_aware:
            context.abort(
                grpc.StatusCode.INVALID_ARGUMENT,
                "rootfs resource overrides require active ResourceAware placement on a Firecracker pool",
            )
        self.rootfs_request = request
        return self.CreateSandbox(request.create, context)

    def CreateSandbox(self, request, context):
        self.last_create = request
        if self.reject_create_with is not None:
            context.abort(self.reject_create_with, self.reject_create_message)
        self.create_time_remaining = context.time_remaining()
        uid = f"uid-{request.request_id}"
        self.sandboxes[(request.namespace, request.request_id)] = (uid, 1)
        self.crs[(request.namespace, request.request_id)] = {
            "metadata": {
                "name": request.request_id,
                "namespace": request.namespace,
                "uid": uid,
                "generation": 1,
                "resourceVersion": "1",
                "creationTimestamp": datetime.now(timezone.utc).isoformat(),
                "labels": {METADATA_PREFIX + key: value for key, value in request.metadata.items()},
                **(
                    {"annotations": dict(request.annotations)}
                    if not self.drop_annotations and request.annotations
                    else {}
                ),
            },
            "spec": {
                "image": request.image,
                "command": list(request.command),
                "poolRef": request.pool_ref,
                "envs": [
                    {"name": k, "value": v} for k, v in sorted(request.envs.items())
                ],
                "actionBindings": [
                    {"handler": b.handler, "input": b.input} for b in request.action_bindings
                ],
                "expireTime": datetime.fromtimestamp(
                    request.expires_at_unix_seconds, timezone.utc
                ).isoformat(),
            },
            "status": {
                "observedGeneration": 1,
                "runtime": {"state": "Creating" if self.create_pending else "Ready"},
                "dataPlane": {"state": "Pending" if self.create_pending else "Ready"},
                "conditions": [
                    {
                        "type": "Ready",
                        "status": "False" if self.create_pending else "True",
                        "observedGeneration": 1,
                    }
                ],
            },
        }
        if self.abort_create_with is not None:
            context.abort(self.abort_create_with, "scripted post-persistence failure")
        seed = {"defaultAction": "deny", "egress": []}
        for binding in request.action_bindings:
            if binding.handler == "egress":
                try:
                    parsed = json.loads(binding.input)
                    if isinstance(parsed, dict):
                        seed = parsed
                except json.JSONDecodeError:
                    pass
        self.policy_records[request.request_id] = {"revision": 1, "policy": seed}
        info = self._info(request.request_id, uid, request.namespace)
        if not self.drop_annotations and request.annotations:
            info.annotations.update(request.annotations)
        if self.create_pending:
            info.runtime.state = pb2.RUNTIME_STATE_CREATING
            info.data_plane.state = pb2.DATA_PLANE_STATE_PENDING
            info.ready = False
        return pb2.CreateSandboxResponse(
            sandbox=info,
            generation=1,
            completion=request.completion,
        )

    def InvokeHandlerAction(self, request, context):
        self.last_relay = request
        self.relay_history.append(request)
        name = request.sandbox.namespaced_name.name
        record = self.policy_records.get(name)
        if request.path.startswith("/policy/"):
            if request.method == "GET":
                if record is None:
                    return pb2.InvokeHandlerActionResponse(
                        result=pb2.HandlerActionResult(status=404, body=b"no recorded policy")
                    )
                return pb2.InvokeHandlerActionResponse(
                    result=pb2.HandlerActionResult(status=200, body=json.dumps(record).encode())
                )
            if request.method == "PATCH":
                if not self.support_policy_patch:
                    return pb2.InvokeHandlerActionResponse(
                        result=pb2.HandlerActionResult(status=405, body=b"method not allowed")
                    )
                if record is None:
                    return pb2.InvokeHandlerActionResponse(
                        result=pb2.HandlerActionResult(status=404, body=b"no recorded policy")
                    )
                from opensandbox_server.api.schema import NetworkRule
                from opensandbox_server.services.fast_sandbox.network_policy import (
                    delete_policy_rules,
                    merge_policy_rules,
                )

                document = json.loads(request.payload)
                expected = document.get("expectedRevision")
                current = record["revision"]
                if expected is not None and expected != current:
                    return pb2.InvokeHandlerActionResponse(
                        result=pb2.HandlerActionResult(status=412, body=b"revision mismatch")
                    )
                if "egress" in document:
                    rules = [NetworkRule.model_validate(r) for r in document["egress"]]
                    next_policy = merge_policy_rules(record["policy"], rules)
                else:
                    next_policy = delete_policy_rules(record["policy"], document.get("deleteTargets") or [])
                updated = {"revision": current + 1, "policy": next_policy}
                self.policy_records[name] = updated
                return pb2.InvokeHandlerActionResponse(
                    result=pb2.HandlerActionResult(status=200, body=json.dumps(updated).encode())
                )
            if request.method == "PUT":
                document = json.loads(request.payload)
                expected = document.get("expectedRevision")
                current = record["revision"] if record else 0
                if expected is not None and expected != current:
                    return pb2.InvokeHandlerActionResponse(
                        result=pb2.HandlerActionResult(status=412, body=b"revision mismatch")
                    )
                updated = {"revision": current + 1, "policy": document["policy"]}
                self.policy_records[name] = updated
                return pb2.InvokeHandlerActionResponse(
                    result=pb2.HandlerActionResult(
                        status=200 if record else 201, body=json.dumps(updated).encode()
                    )
                )
            if request.method == "DELETE":
                if record is None:
                    return pb2.InvokeHandlerActionResponse(
                        result=pb2.HandlerActionResult(status=404, body=b"no recorded policy")
                    )
                tombstone = {
                    "revision": record["revision"] + 1,
                    "policy": {"defaultAction": "deny", "egress": []},
                }
                self.policy_records[name] = tombstone
                return pb2.InvokeHandlerActionResponse(
                    result=pb2.HandlerActionResult(status=204, body=b"")
                )
        return pb2.InvokeHandlerActionResponse(
            result=pb2.HandlerActionResult(status=404, body=b"unknown relay path")
        )

    def GetSandbox(self, request, context):
        self.last_get = request
        namespace = request.sandbox.namespaced_name.namespace
        name = request.sandbox.namespaced_name.name
        if error := self.get_error_by_namespace.get(namespace):
            context.abort(error, "scripted get failure")
        current = self.sandboxes.get((namespace, name))
        if current is None:
            return context.abort(grpc.StatusCode.NOT_FOUND, "not found")
        uid, generation = current
        if request.sandbox.expected_uid and request.sandbox.expected_uid != uid:
            context.abort(grpc.StatusCode.ABORTED, "uid fence rejected")
        if request.expected_generation and request.expected_generation != generation:
            context.abort(grpc.StatusCode.ABORTED, "generation fence rejected")
        return pb2.GetSandboxResponse(
            sandbox=self._info(name, uid, namespace), generation=generation
        )

    def UpdateSandbox(self, request, context):
        self.last_update = request
        if self.abort_update_with is not None:
            context.abort(self.abort_update_with, "scripted update failure")
        namespace = request.sandbox.namespaced_name.namespace
        name = request.sandbox.namespaced_name.name
        current = self.sandboxes.get((namespace, name))
        if current is None:
            return context.abort(grpc.StatusCode.NOT_FOUND, "not found")
        uid, generation = current
        if request.sandbox.expected_uid != uid or (
            request.expected_generation and request.expected_generation != generation
        ):
            context.abort(grpc.StatusCode.ABORTED, "fence rejected")
        self.sandboxes[(namespace, name)] = (uid, generation + 1)
        cr = self.crs[(namespace, name)]
        cr["metadata"]["generation"] = generation + 1
        cr["metadata"]["resourceVersion"] = str(generation + 1)
        if request.HasField("expires_at_unix_seconds"):
            cr["spec"]["expireTime"] = datetime.fromtimestamp(
                request.expires_at_unix_seconds, timezone.utc
            ).isoformat()
        if request.HasField("action_bindings"):
            cr["spec"]["actionBindings"] = [
                {"handler": b.handler, "input": b.input} for b in request.action_bindings.items
            ]
        for key, value in request.metadata_upsert.items():
            cr["metadata"]["labels"][METADATA_PREFIX + key] = value
        for key in request.metadata_delete_keys:
            cr["metadata"]["labels"].pop(METADATA_PREFIX + key, None)
        return pb2.UpdateSandboxResponse(
            sandbox=pb2.SandboxIdentity(uid=uid, name=name, namespace=namespace),
            committed_generation=generation + 1,
        )

    def DeleteSandbox(self, request, context):
        self.last_delete = request
        namespace = request.sandbox.namespaced_name.namespace
        name = request.sandbox.namespaced_name.name
        current = self.sandboxes.get((namespace, name))
        if current is None:
            return context.abort(grpc.StatusCode.NOT_FOUND, "not found")
        uid, _ = current
        if request.sandbox.expected_uid != uid:
            context.abort(grpc.StatusCode.ABORTED, "uid fence rejected")
        self.sandboxes.pop((namespace, name))
        cr = self.crs.get((namespace, name))
        if cr and cr["metadata"].get("finalizers"):
            cr["metadata"]["deletionTimestamp"] = datetime.now(timezone.utc).isoformat()
            cr["metadata"]["resourceVersion"] = "deleting"
        else:
            self.crs.pop((namespace, name), None)
        return pb2.DeleteResponse()

    def _cr_runtime_state(self, namespace: str, name: str) -> str:
        cr = self.crs.get((namespace, name)) or {}
        return (cr.get("status") or {}).get("runtime", {}).get("state", "")

    def PauseSandbox(self, request, context):
        self.pause_requests.append(request)
        namespace = request.sandbox.namespaced_name.namespace
        name = request.sandbox.namespaced_name.name
        current = self.sandboxes.get((namespace, name))
        if current is None:
            return context.abort(grpc.StatusCode.NOT_FOUND, "not found")
        uid, generation = current
        if request.sandbox.expected_uid and request.sandbox.expected_uid != uid:
            context.abort(grpc.StatusCode.ABORTED, "uid fence rejected")
        previous_state = self._cr_runtime_state(namespace, name)
        # Only a terminal runtime refuses the pause.
        if previous_state in ("Stopped", "Stopping", "Failed"):
            context.abort(
                grpc.StatusCode.FAILED_PRECONDITION,
                "only a Ready runtime can be paused",
            )
        if self.abort_pause_with is not None:
            context.abort(self.abort_pause_with, "scripted pause failure")
        generation += 1
        self.sandboxes[(namespace, name)] = (uid, generation)
        cr = self.crs.get((namespace, name))
        if cr:
            cr["spec"]["state"] = "Paused"
            cr["metadata"].update(generation=generation, resourceVersion=f"{generation}-status")
            cr["status"]["observedGeneration"] = generation
            cr["status"]["runtime"]["state"] = (
                previous_state if previous_state in ("Paused", "Publishing") else "Pausing"
            )
        info = self._info(name, uid, namespace)
        if previous_state == "Paused":
            info.runtime.state = pb2.RUNTIME_STATE_PAUSED
            info.ready = False
        elif previous_state == "Publishing":
            info.runtime.state = pb2.RUNTIME_STATE_PUBLISHING
            info.ready = False
        elif previous_state == "Pausing":
            info.runtime.state = pb2.RUNTIME_STATE_PAUSING
            info.ready = False
        return pb2.PauseSandboxResponse(sandbox=info, generation=generation)

    def ResumeSandbox(self, request, context):
        self.resume_requests.append(request)
        namespace = request.sandbox.namespaced_name.namespace
        name = request.sandbox.namespaced_name.name
        current = self.sandboxes.get((namespace, name))
        if current is None:
            return context.abort(grpc.StatusCode.NOT_FOUND, "not found")
        uid, generation = current
        if request.sandbox.expected_uid and request.sandbox.expected_uid != uid:
            context.abort(grpc.StatusCode.ABORTED, "uid fence rejected")
        # A durably Paused sandbox without a checkpoint is unresumable.
        cr = self.crs.get((namespace, name)) or {}
        runtime_status = (cr.get("status") or {}).get("runtime") or {}
        if runtime_status.get("state") == "Paused" and not runtime_status.get("checkpoint"):
            context.abort(
                grpc.StatusCode.FAILED_PRECONDITION,
                "no recorded checkpoint; resume is impossible",
            )
        if self.abort_resume_with is not None:
            context.abort(self.abort_resume_with, self.abort_resume_message)
        generation += 1
        self.sandboxes[(namespace, name)] = (uid, generation)
        if cr:
            cr["spec"]["state"] = "Running"
            cr["metadata"].update(generation=generation, resourceVersion=f"{generation}-status")
            cr["status"]["observedGeneration"] = generation
            cr["status"]["runtime"]["state"] = "Resuming"
        info = self._info(name, uid, namespace)
        info.runtime.state = pb2.RUNTIME_STATE_RESUMING
        info.ready = False
        info.expires_at_unix_seconds = self.resume_expires_at_unix_seconds
        return pb2.ResumeSandboxResponse(sandbox=info, generation=generation)

    def GetSandboxDiagnostics(self, request, context):
        sandbox = self.sandboxes.get((request.namespace, request.sandbox_name))
        if sandbox is None:
            return context.abort(grpc.StatusCode.NOT_FOUND, "not found")
        uid, _ = sandbox
        info = self._info(request.sandbox_name, uid, request.namespace)
        info.runtime.state = self.diagnostic_runtime_state
        return pb2.SandboxDiagnosticsResponse(
            sandbox=info,
            assignment_state="assigned",
            events=[
                pb2.SandboxDiagnosticEvent(
                    timestamp_unix_nano=1,
                    level="Info",
                    source="fastlet",
                    phase="Ready",
                    message="sandbox ready",
                )
            ],
        )

    def GetPool(self, request, context):
        self.get_pool_calls += 1
        pool = self.pools.get((request.namespace, request.pool_name))
        if pool is None:
            return context.abort(grpc.StatusCode.NOT_FOUND, "pool not found")
        profile = pool["spec"]["sandboxResources"]
        return pb2.PoolInfo(
            namespace=request.namespace,
            name=request.pool_name,
            sandbox_cpu=str(profile.get("cpu") or ""),
            sandbox_memory=str(profile.get("memory") or ""),
            sandbox_resource_profile=pb2.SandboxResourceProfileInfo(
                mode=(
                    pb2.SANDBOX_RESOURCE_MODE_RESOURCE_AWARE
                    if profile.get("mode") == "ResourceAware"
                    else pb2.SANDBOX_RESOURCE_MODE_LEGACY_SLOT
                )
            ),
        )


@pytest.fixture
def http_fsb(monkeypatch, fastpath_tls):
    ca, key = fastpath_tls
    fake = _FakeFastPathService()
    grpc_server = grpc.server(futures.ThreadPoolExecutor(max_workers=4))
    pb2_grpc.add_FastPathServiceServicer_to_server(fake, grpc_server)
    port = grpc_server.add_secure_port("127.0.0.1:0", grpc.ssl_server_credentials([
        (key.read_bytes(), ca.read_bytes()),
    ]))
    grpc_server.start()

    config = AppConfig(
        server=ServerConfig(
            host="0.0.0.0",
            port=8080,
            api_key="x",
            max_sandbox_timeout_seconds=7200,
        ),
        runtime=RuntimeConfig(type="kubernetes", execd_image="ghcr.io/opensandbox/execd:latest"),
        kubernetes=KubernetesRuntimeConfig(namespace="ns-1"),
    )
    fastpath = FastPathClient(endpoint=f"127.0.0.1:{port}",
                              token_source=Mock(token=lambda: "test-caller"),
                              tls_ca_file=str(ca))
    with patch.object(K8sClient, "_load_config"):
        k8s = K8sClient(KubernetesRuntimeConfig())
    monkeypatch.setattr(WorkloadInformer, "start", lambda self: None)
    api = Mock(spec=CustomObjectsApi)
    api.get_api_resources.return_value = V1APIResourceList(
        group_version="sandbox.fast.io/v1alpha2",
        resources=[
            V1APIResource(
                name="sandboxes",
                singular_name="sandbox",
                kind="Sandbox",
                namespaced=True,
                verbs=["get", "list", "watch"],
            )
        ],
    )

    def get_cr(**kwargs):
        # SandboxPool reads share the mocked API with Sandbox CR reads.
        store = fake.pools if kwargs["plural"] == "sandboxpools" else fake.crs
        cr = store.get((kwargs["namespace"], kwargs["name"]))
        if cr is None:
            raise ApiException(status=404)
        return deepcopy(cr)

    def list_crs(**kwargs):
        store = fake.pools if kwargs["plural"] == "sandboxpools" else fake.crs
        return {
            "metadata": {"resourceVersion": "1"},
            "items": [
                deepcopy(cr)
                for (namespace, _), cr in store.items()
                if namespace == kwargs["namespace"]
            ],
        }

    api.get_namespaced_custom_object.side_effect = get_cr
    api.list_namespaced_custom_object.side_effect = list_crs
    k8s._custom_objects_api = api
    service = FastSandboxService(config, fastpath_client=fastpath, k8s_client=k8s)
    monkeypatch.setattr(lifecycle, "sandbox_service", service)

    app = FastAPI()
    app.add_middleware(RequestIdMiddleware)
    app.include_router(lifecycle.router, prefix="/v1")
    app.include_router(network_policy.router, prefix="/v1")
    try:
        with TestClient(app) as client:
            yield client, fake, service
    finally:
        service.close()
        grpc_server.stop(None)


def test_http_create_calls_fastpath_with_ready_completion(http_fsb):
    client, fake, service = http_fsb
    response = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python", "-m", "http.server"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
            "metadata": {"team": "agents"},
        },
    )

    assert response.status_code == 202
    body = response.json()
    assert body["id"].startswith("fsb-")
    assert body["status"]["state"] == "Running"
    assert body["metadata"] == {"team": "agents"}
    assert fake.last_create.request_id == body["id"]
    assert fake.last_create.completion == pb2.CREATE_COMPLETION_READY
    assert fake.create_time_remaining > service._k8s.fastpath_wait_ready_seconds


def _annotation_api(service: FastSandboxService) -> Mock:
    return service._cr_reader._kubernetes()._custom_objects_api  # type: ignore[return-value]


def test_http_create_persists_idle_policy_annotation(http_fsb):
    client, fake, service = http_fsb
    api = _annotation_api(service)

    response = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
            "lifecycle": {
                "idlePolicy": {"idleTimeoutSeconds": 300, "onIdle": "pause"},
            },
        },
    )

    assert response.status_code == 202
    sandbox_id = response.json()["id"]
    api.patch_namespaced_custom_object.assert_called_once()
    kwargs = api.patch_namespaced_custom_object.call_args.kwargs
    assert kwargs["group"] == "sandbox.fast.io"
    assert kwargs["version"] == "v1alpha2"
    assert kwargs["namespace"] == "ns-1"
    assert kwargs["name"] == sandbox_id
    annotation = kwargs["body"]["metadata"]["annotations"]["sandbox.opensandbox.io/idle-policy"]
    assert json.loads(annotation) == {
        "idleTimeoutSeconds": 300,
        "onIdle": "pause",
        "wakeOnAccess": True,
    }


def test_http_create_wake_only_policy_annotation(http_fsb):
    client, fake, service = http_fsb
    api = _annotation_api(service)

    response = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
            "lifecycle": {"idlePolicy": {"wakeOnAccess": False}},
        },
    )

    assert response.status_code == 202
    annotation = (
        api.patch_namespaced_custom_object.call_args.kwargs["body"]["metadata"][
            "annotations"
        ]["sandbox.opensandbox.io/idle-policy"]
    )
    assert json.loads(annotation) == {"wakeOnAccess": False}


def test_http_create_probe_policy_annotation_applies_default_timeout(http_fsb):
    client, fake, service = http_fsb
    api = _annotation_api(service)

    response = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
            "lifecycle": {
                "idlePolicy": {
                    "idleTimeoutSeconds": 300,
                    "onIdle": "pause",
                    "activeProbe": {"port": 8080, "path": "/active"},
                },
            },
        },
    )

    assert response.status_code == 202
    annotation = (
        api.patch_namespaced_custom_object.call_args.kwargs["body"]["metadata"][
            "annotations"
        ]["sandbox.opensandbox.io/idle-policy"]
    )
    assert json.loads(annotation) == {
        "idleTimeoutSeconds": 300,
        "onIdle": "pause",
        "wakeOnAccess": True,
        "activeProbe": {"port": 8080, "path": "/active", "timeoutSeconds": 2},
    }


def test_http_create_without_idle_policy_skips_annotation_write(http_fsb):
    client, fake, service = http_fsb
    api = _annotation_api(service)

    response = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
        },
    )

    assert response.status_code == 202
    api.patch_namespaced_custom_object.assert_not_called()


def test_http_create_rejects_idle_timeout_above_activity_ttl(http_fsb):
    client, fake, service = http_fsb
    api = _annotation_api(service)

    response = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
            "lifecycle": {
                "idlePolicy": {"idleTimeoutSeconds": 3000, "onIdle": "pause"},
            },
        },
    )

    assert response.status_code == 400
    assert "activity_ttl_seconds" in response.json()["detail"]["message"]
    assert fake.last_create is None  # rejected before any side effect
    api.patch_namespaced_custom_object.assert_not_called()


def test_http_create_survives_idle_policy_annotation_write_failure(http_fsb):
    client, fake, service = http_fsb
    api = _annotation_api(service)
    api.patch_namespaced_custom_object.side_effect = ApiException(status=403)

    response = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
            "lifecycle": {
                "idlePolicy": {"idleTimeoutSeconds": 300, "onIdle": "pause"},
            },
        },
    )

    # A failed policy write must not fail the create; sandbox stays unpolicied.
    assert response.status_code == 202
    assert fake.last_create is not None


def test_http_create_recovers_an_ambiguous_post_persistence_failure(http_fsb):
    client, fake, _ = http_fsb
    fake.abort_create_with = grpc.StatusCode.INTERNAL

    response = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
        },
    )

    assert response.status_code == 202
    sandbox_id = response.json()["id"]
    assert sandbox_id.startswith("fsb-")
    assert fake.last_get is not None
    assert ("ns-1", sandbox_id) in fake.sandboxes


def test_http_create_rejects_timeout_pool_mismatch_and_unreadable_extension(http_fsb):
    client, fake, _ = http_fsb
    base = {
        "image": {"uri": "python:3.11"},
        "entrypoint": ["python"],
        "timeout": 3600,
        "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
    }

    too_long = client.post("/v1/sandboxes", json={**base, "timeout": 10**9})
    pool_mismatch = client.post(
        "/v1/sandboxes",
        json={**base, "resourceLimits": {"cpu": "1", "memory": "512Mi"}},
    )
    # A pool that declares no cpu/memory: every caller limit is undefined.
    fake.pools[_DEFAULT_POOL]["spec"]["sandboxResources"] = {"pids": 128}
    empty_pool_profile = client.post("/v1/sandboxes", json=base)

    assert too_long.status_code == 400
    assert pool_mismatch.status_code == 400
    assert "resourceLimits" in pool_mismatch.json()["detail"]["message"]
    assert empty_pool_profile.status_code == 400
    assert (
        "not defined by the selected SandboxPool" in empty_pool_profile.json()["detail"]["message"]
    )


def _pool_cr_reads(service: FastSandboxService) -> int:
    """Direct SandboxPool GETs the server made against the mocked API."""
    gets = service._kubernetes_client()._custom_objects_api.get_namespaced_custom_object  # type: ignore[union-attr]
    return sum(call.kwargs["plural"] == "sandboxpools" for call in gets.call_args_list)


def _restore_rootfs_snapshot(monkeypatch) -> dict:
    """Publish a ready RootfsOnly snapshot and return its restore request body."""
    from opensandbox_server.services.snapshot_models import (
        SnapshotRecord,
        SnapshotRestoreConfig,
        SnapshotState,
        SnapshotStatusRecord,
    )

    repo = Mock()
    repo.get.return_value = SnapshotRecord(
        id="snap-rootfs",
        source_sandbox_id="old",
        mode="rootfsOnly",
        restore_config=SnapshotRestoreConfig(
            backend="fsb", image="native-source", limits={"cpu": "500m", "memory": "1Gi"},
            runtime_envs={},
        ),
        status=SnapshotStatusRecord(state=SnapshotState.READY),
    )
    monkeypatch.setattr(
        "opensandbox_server.services.snapshot_restore.get_snapshot_repository", lambda: repo
    )
    return {"snapshotId": "snap-rootfs", "timeout": 600}


def test_http_create_resolves_pool_from_cr_without_get_pool(http_fsb):
    """Steady-state creates make no FastPath GetPool call: the pool-mode gate
    and the default profile come from the informer-backed SandboxPool read."""
    client, fake, _ = http_fsb
    base = {
        "image": {"uri": "python:3.11"},
        "entrypoint": ["python"],
        "timeout": 3600,
        "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
    }

    assert client.post("/v1/sandboxes", json=base).status_code == 202
    mismatch = client.post(
        "/v1/sandboxes", json={**base, "resourceLimits": {"cpu": "1", "memory": "512Mi"}}
    )

    assert mismatch.status_code == 400
    assert "does not match the SandboxPool profile" in mismatch.json()["detail"]["message"]
    assert fake.get_pool_calls == 0


def test_http_create_compares_limits_with_cr_quantities_canonically(http_fsb):
    """SandboxPool quantities may be numbers or strings; they compare with the
    request exactly like the canonical strings FastPath GetPool reported."""
    client, fake, _ = http_fsb
    fake.pools[_DEFAULT_POOL] = _pool_cr(cpu=1, memory="0.5Gi")

    response = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "1000m", "memory": "512Mi"},
        },
    )

    assert response.status_code == 202, response.text
    assert fake.get_pool_calls == 0


def test_http_create_unknown_pool_is_404_without_get_pool(http_fsb):
    client, fake, _ = http_fsb

    response = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
            "extensions": {"poolRef": "ghost-pool"},
        },
    )

    assert response.status_code == 404
    assert response.json()["detail"]["code"] == SandboxErrorCodes.FSB_POOL_NOT_FOUND
    assert fake.get_pool_calls == 0
    assert fake.last_create is None


def test_http_create_falls_back_to_get_pool_until_pool_rbac_converges(http_fsb):
    """Plain image creates remain available through FastPath GetPool during
    an RBAC outage; the watch takes over by itself once it converges."""
    client, fake, service = http_fsb
    body = {
        "image": {"uri": "python:3.11"}, "entrypoint": ["sleep", "600"], "timeout": 600,
        "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
    }
    api = service._kubernetes_client()._custom_objects_api
    serve_cr = api.get_namespaced_custom_object.side_effect

    def forbid_pool_cr(**kwargs):
        # Only sandboxpools is denied: the server image is newer than its
        # ClusterRole.
        if kwargs["plural"] == "sandboxpools":
            raise ApiException(status=403, reason="Forbidden")
        return serve_cr(**kwargs)

    def create() -> None:
        response = client.post("/v1/sandboxes", json=body)
        assert response.status_code == 202, response.text
        assert fake.last_create.request_id == response.json()["id"]
        assert [b.handler for b in fake.last_create.action_bindings] == ["egress"]
        assert fake.rootfs_request is None

    # The app's dictConfig disables propagation, so caplog cannot see app records.
    fallback_warnings = BufferingHandler(capacity=10)
    service_logger = logging.getLogger("opensandbox_server.services.fast_sandbox.service")
    service_logger.addHandler(fallback_warnings)

    def outages_reported() -> int:
        return sum(
            "falling back to FastPath GetPool" in record.getMessage()
            for record in fallback_warnings.buffer
        )

    fake.pool_is_resource_aware = True
    api.get_namespaced_custom_object.side_effect = forbid_pool_cr
    try:
        create()
        # Plain images need no runtime-init capability; log the outage once.
        create()
        assert fake.get_pool_calls == 2
        assert outages_reported() == 1

        # RBAC converged: creates read the CR again and never call GetPool.
        api.get_namespaced_custom_object.side_effect = serve_cr
        create()
        assert fake.get_pool_calls == 2

        # A later outage is reported again.
        api.get_namespaced_custom_object.side_effect = forbid_pool_cr
        create()
        assert fake.get_pool_calls == 3
        assert outages_reported() == 2
    finally:
        service_logger.removeHandler(fallback_warnings)


def test_http_create_follows_recreated_pool_mode_in_real_time(http_fsb, monkeypatch):
    """A same-name SandboxPool recreate with a flipped mode reaches the next
    create through the watch, replacing the former 15-minute TTL cache."""
    client, fake, service = http_fsb
    body = _restore_rootfs_snapshot(monkeypatch)
    fake.pools[_DEFAULT_POOL] = _pool_cr(handlers=("egress", "runtime-init"))

    # LegacySlot: RootfsOnly restores ride the standard CreateSandbox.
    assert client.post("/v1/sandboxes", json=body).status_code == 202
    assert fake.rootfs_request is None
    informer = service._kubernetes_client()._lookup_informer(
        "sandbox.fast.io", "v1alpha2", "sandboxpools", "ns-1"
    )
    assert informer._full_resync()

    # Until the watch reports it, the synced cache is the source of truth.
    legacy = deepcopy(fake.pools[_DEFAULT_POOL])
    fake.pools[_DEFAULT_POOL] = _pool_cr(resource_aware=True, handlers=("egress", "runtime-init"))
    fake.pools[_DEFAULT_POOL]["metadata"]["uid"] = "pool-uid-2"
    reads = _pool_cr_reads(service)
    assert client.post("/v1/sandboxes", json=body).status_code == 202
    assert fake.rootfs_request is None
    assert _pool_cr_reads(service) == reads

    informer._handle_event({"type": "DELETED", "object": legacy})
    informer._handle_event({"type": "ADDED", "object": deepcopy(fake.pools[_DEFAULT_POOL])})
    assert client.post("/v1/sandboxes", json=body).status_code == 202
    assert fake.rootfs_request is not None
    assert _pool_cr_reads(service) == reads
    assert fake.get_pool_calls == 0


def test_http_create_expiry_stays_anchored_at_created_at(http_fsb, monkeypatch):
    """A cold or stale pool cache makes the create wait on a live API-server GET
    before the request is mapped; that wait must not extend the sandbox TTL."""

    class LaterDatetime(datetime):
        """The clock as the mapping would read it once that wait is over."""

        @classmethod
        def now(cls, tz=None):
            return datetime.now(tz) + timedelta(seconds=5)

    monkeypatch.setattr(create_mapping, "datetime", LaterDatetime)
    client, _, _ = http_fsb

    response = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
        },
    )

    assert response.status_code == 202, response.text
    created = datetime.fromisoformat(response.json()["createdAt"].replace("Z", "+00:00"))
    expires = datetime.fromisoformat(response.json()["expiresAt"].replace("Z", "+00:00"))
    assert expires == created.replace(microsecond=0) + timedelta(seconds=3600)


def test_http_read_and_metadata_patch_use_cr_fields(http_fsb):
    client, fake, _ = http_fsb
    created = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python", "-m", "http.server"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
            "metadata": {"team": "agents", "remove-me": "yes"},
        },
    ).json()
    sandbox_id = created["id"]

    responses = [
        client.get(f"/v1/sandboxes/{sandbox_id}"),
        client.patch(
            f"/v1/sandboxes/{sandbox_id}/metadata",
            json={"team": "platform", "remove-me": None},
        ),
        client.get("/v1/sandboxes", params={"pageSize": 10}),
    ]

    assert [response.status_code for response in responses] == [200, 200, 200]
    fetched, patched, listed = [response.json() for response in responses]
    cr = fake.crs[("ns-1", sandbox_id)]
    assert fetched["image"] == {"uri": "python:3.11"}
    assert fetched["entrypoint"] == ["python", "-m", "http.server"]
    assert datetime.fromisoformat(
        fetched["createdAt"].replace("Z", "+00:00")
    ) == datetime.fromisoformat(cr["metadata"]["creationTimestamp"])
    assert fetched["metadata"] == {"team": "agents", "remove-me": "yes"}
    assert patched["metadata"] == {"team": "platform"}
    assert fake.last_update.sandbox.expected_uid == cr["metadata"]["uid"]
    assert fake.last_update.expected_generation == 1
    assert listed["items"][0]["metadata"] == patched["metadata"]
    assert listed["pagination"]["totalItems"] == 1


@pytest.mark.parametrize("key", ["example.com/team", "Team", "team_name"])
def test_http_metadata_patch_rejects_keys_create_rejects(http_fsb, key):
    client, fake, _ = http_fsb
    sandbox_id = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python", "-m", "http.server"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
        },
    ).json()["id"]

    created = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python", "-m", "http.server"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
            "metadata": {key: "x"},
        },
    )
    patched = client.patch(f"/v1/sandboxes/{sandbox_id}/metadata", json={key: "x"})

    assert created.status_code == 400
    assert patched.status_code == 400
    assert patched.json()["detail"]["code"] == SandboxErrorCodes.INVALID_METADATA_LABEL
    assert fake.last_update is None


def test_http_metadata_patch_checks_keys_only(http_fsb):
    client, fake, _ = http_fsb
    sandbox_id = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python", "-m", "http.server"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
        },
    ).json()["id"]

    # An empty value is a valid label value, and a key is removed whatever its form.
    patched = client.patch(
        f"/v1/sandboxes/{sandbox_id}/metadata",
        json={"team": "", "Team": None},
    )

    assert patched.status_code == 200
    assert dict(fake.last_update.metadata_upsert) == {"team": ""}
    assert list(fake.last_update.metadata_delete_keys) == ["Team"]


@pytest.fixture
def persisted_fsb(http_fsb):
    client, fake, service = http_fsb
    response = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
            "metadata": {"team": "agents"},
        },
    )
    assert response.status_code == 202
    sandbox_id = response.json()["id"]
    return client, fake, service, sandbox_id


def test_cr_reads_do_not_depend_on_fastpath_and_remain_tenant_scoped(persisted_fsb):
    client, fake, service, sandbox_id = persisted_fsb
    fake.get_error_by_namespace["ns-1"] = grpc.StatusCode.UNAVAILABLE
    other = deepcopy(fake.crs[("ns-1", sandbox_id)])
    other["metadata"]["namespace"] = "tenant-a"
    other["metadata"]["labels"][METADATA_PREFIX + "team"] = "other"
    fake.crs[("tenant-a", sandbox_id)] = other
    assert client.get(f"/v1/sandboxes/{sandbox_id}").status_code == 200
    previous = get_current_tenant()
    try:
        set_current_tenant(TenantEntry(name="tenant-a", namespace="tenant-a"))
        assert client.get(f"/v1/sandboxes/{sandbox_id}").json()["metadata"] == {"team": "other"}
        listed = client.get("/v1/sandboxes").json()
        assert listed["pagination"]["totalItems"] == 1
        assert listed["items"][0]["metadata"] == {"team": "other"}
        set_current_tenant(TenantEntry(name="empty", namespace="empty"))
        assert client.get(f"/v1/sandboxes/{sandbox_id}").status_code == 404
        assert client.get("/v1/sandboxes").json()["items"] == []
    finally:
        set_current_tenant(previous)


def test_cr_watch_and_fastpath_mutations_refresh_http_reads(persisted_fsb, monkeypatch):
    client, fake, service, sandbox_id = persisted_fsb
    k8s = service._cr_reader._client
    monkeypatch.setattr(WorkloadInformer, "start", lambda self: None)
    url = f"/v1/sandboxes/{sandbox_id}"
    assert client.get(url).json()["status"]["state"] == "Running"
    informer = k8s._lookup_informer("sandbox.fast.io", "v1alpha2", "sandboxes", "ns-1")
    assert informer._full_resync()

    cr = fake.crs[("ns-1", sandbox_id)]
    cr["status"]["dataPlane"]["state"] = "Pending"
    informer._handle_event({"type": "MODIFIED", "object": deepcopy(cr)})
    assert client.get(url).json()["status"]["state"] == "Pending"

    patched = client.patch(url + "/metadata", json={"team": "platform"})
    assert patched.status_code == 200
    assert patched.json()["metadata"] == {"team": "platform"}
    assert client.get("/v1/sandboxes").json()["items"][0]["metadata"] == {"team": "platform"}

    assert informer._full_resync()
    expires = (datetime.now(timezone.utc) + timedelta(hours=2)).replace(microsecond=0)
    assert (
        client.post(url + "/renew-expiration", json={"expiresAt": expires.isoformat()}).status_code
        == 200
    )
    assert (
        datetime.fromisoformat(client.get(url).json()["expiresAt"].replace("Z", "+00:00"))
        == expires
    )

    cr["status"]["runtime"]["state"] = "Stopped"
    assert informer._full_resync()
    assert client.get(url).json()["status"]["state"] == "Terminated"
    fake.crs.pop(("ns-1", sandbox_id))
    informer._handle_event({"type": "DELETED", "object": deepcopy(cr)})
    assert client.get(url).status_code == 404
    assert client.get("/v1/sandboxes").json()["items"] == []


def test_fastpath_mutations_preserve_other_cached_sandboxes_without_resync_invalidation(
    persisted_fsb, monkeypatch
):
    """Per-object tracking keeps untouched sandboxes cached across every fsb mutation."""
    client, fake, service, sbx_a = persisted_fsb
    k8s = service._cr_reader._client
    api = k8s._custom_objects_api
    monkeypatch.setattr(WorkloadInformer, "start", lambda self: None)

    assert client.get(f"/v1/sandboxes/{sbx_a}").status_code == 200
    informer = k8s._lookup_informer("sandbox.fast.io", "v1alpha2", "sandboxes", "ns-1")
    assert informer._full_resync() is True

    def sandbox_gets() -> int:
        return sum(
            1
            for call in api.get_namespaced_custom_object.call_args_list
            if call.kwargs.get("plural") == "sandboxes"
        )

    gets_before = sandbox_gets()

    # Create a second sandbox: sbx_a must stay a cache hit, and informer stays synced.
    sbx_b = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
            "metadata": {"team": "agents"},
        },
    ).json()["id"]
    assert informer._has_synced is True
    assert informer._invalidation_generation == 0
    assert client.get(f"/v1/sandboxes/{sbx_a}").status_code == 200
    assert sandbox_gets() == gets_before

    # WATCH delivers Ready for sbx_b -> sbx_b itself is immediately confirmed in cache.
    informer._handle_event({"type": "ADDED", "object": deepcopy(fake.crs[("ns-1", sbx_b)])})
    assert client.get(f"/v1/sandboxes/{sbx_b}").json()["status"]["state"] == "Running"
    assert sandbox_gets() == gets_before

    # Metadata patch: live-reads sbx_b once (promoting to exact rv), keeps sbx_a cached.
    patched = client.patch(f"/v1/sandboxes/{sbx_b}/metadata", json={"team": "platform"})
    assert patched.status_code == 200
    assert patched.json()["metadata"] == {"team": "platform"}
    gets_after_patch = sandbox_gets()
    assert gets_after_patch == gets_before + 1
    assert client.get(f"/v1/sandboxes/{sbx_a}").status_code == 200
    assert sandbox_gets() == gets_after_patch
    informer._handle_event({"type": "MODIFIED", "object": deepcopy(fake.crs[("ns-1", sbx_b)])})
    assert client.get(f"/v1/sandboxes/{sbx_b}").json()["metadata"] == {"team": "platform"}
    assert sandbox_gets() == gets_after_patch

    # Renew expiration: sbx_a stays cached; WATCH confirms sbx_b via committed_generation.
    expires = (datetime.now(timezone.utc) + timedelta(hours=2)).replace(microsecond=0)
    assert (
        client.post(
            f"/v1/sandboxes/{sbx_b}/renew-expiration",
            json={"expiresAt": expires.isoformat()},
        ).status_code
        == 200
    )
    assert client.get(f"/v1/sandboxes/{sbx_a}").status_code == 200
    assert sandbox_gets() == gets_after_patch
    informer._handle_event({"type": "MODIFIED", "object": deepcopy(fake.crs[("ns-1", sbx_b)])})
    assert (
        datetime.fromisoformat(
            client.get(f"/v1/sandboxes/{sbx_b}").json()["expiresAt"].replace("Z", "+00:00")
        )
        == expires
    )
    assert sandbox_gets() == gets_after_patch

    # Pause + resume: sbx_a stays cached throughout, no full-resync invalidation.
    assert client.post(f"/v1/sandboxes/{sbx_b}/pause").status_code == 202
    assert client.get(f"/v1/sandboxes/{sbx_a}").status_code == 200
    assert sandbox_gets() == gets_after_patch
    informer._handle_event({"type": "MODIFIED", "object": deepcopy(fake.crs[("ns-1", sbx_b)])})
    assert client.post(f"/v1/sandboxes/{sbx_b}/resume").status_code == 202
    assert client.get(f"/v1/sandboxes/{sbx_a}").status_code == 200
    assert sandbox_gets() == gets_after_patch
    informer._handle_event({"type": "MODIFIED", "object": deepcopy(fake.crs[("ns-1", sbx_b)])})

    # Delete sbx_b: uses cached CR for sbx_b, tracks per-object delete, keeps sbx_a cached.
    deleted_cr = deepcopy(fake.crs[("ns-1", sbx_b)])
    assert client.delete(f"/v1/sandboxes/{sbx_b}").status_code == 204
    assert client.get(f"/v1/sandboxes/{sbx_a}").status_code == 200
    assert sandbox_gets() == gets_after_patch
    assert informer._has_synced is True
    assert informer._invalidation_generation == 0
    informer._handle_event({"type": "DELETED", "object": deleted_cr})
    assert informer._pending_writes == {}


def test_create_confirm_waits_for_ready_status_before_serving_from_cache(
    persisted_fsb, monkeypatch
):
    """When CreateSandbox returns Running, an earlier Pending ADDED event cannot confirm it."""
    client, fake, service, sbx_a = persisted_fsb
    k8s = service._cr_reader._client
    monkeypatch.setattr(WorkloadInformer, "start", lambda self: None)

    assert client.get(f"/v1/sandboxes/{sbx_a}").status_code == 200
    informer = k8s._lookup_informer("sandbox.fast.io", "v1alpha2", "sandboxes", "ns-1")
    assert informer._full_resync() is True

    sbx_b = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
        },
    ).json()["id"]

    # WATCH may still be replaying an older object with the same name.
    old = deepcopy(fake.crs[("ns-1", sbx_b)])
    old["metadata"].update(uid="old", resourceVersion="old-rv")
    informer._handle_event({"type": "ADDED", "object": old})
    assert informer.list_if_synced() is None
    old["metadata"]["resourceVersion"] = "old-deleted"
    informer._handle_event({"type": "DELETED", "object": old})
    assert informer.list_if_synced() is None
    assert informer.get_if_synced(sbx_a) is not None

    # Simulate an early ADDED event before Ready status landed.
    pending_cr = deepcopy(fake.crs[("ns-1", sbx_b)])
    pending_cr["metadata"]["resourceVersion"] = "1-pending"
    pending_cr["status"] = {"observedGeneration": 1, "runtime": {"state": "Starting"}}
    informer._handle_event({"type": "ADDED", "object": pending_cr})

    assert informer.get_if_synced(sbx_b) is None
    assert informer.get_if_synced(sbx_a) is not None

    # Ready MODIFIED confirms sbx_b.
    ready_cr = deepcopy(fake.crs[("ns-1", sbx_b)])
    ready_cr["metadata"]["resourceVersion"] = "2-ready"
    informer._handle_event({"type": "MODIFIED", "object": ready_cr})
    assert informer.get_if_synced(sbx_b) == ready_cr


def test_rejected_create_does_not_leave_orphaned_pending_write(persisted_fsb, monkeypatch):
    """Pre-persistence create rejections must not block subsequent list_if_synced()."""
    client, fake, service, sbx_a = persisted_fsb
    k8s = service._cr_reader._client
    monkeypatch.setattr(WorkloadInformer, "start", lambda self: None)

    assert client.get(f"/v1/sandboxes/{sbx_a}").status_code == 200
    informer = k8s._lookup_informer("sandbox.fast.io", "v1alpha2", "sandboxes", "ns-1")
    assert informer._full_resync() is True

    fake.reject_create_with = grpc.StatusCode.INVALID_ARGUMENT
    resp = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
        },
    )
    assert resp.status_code == 400
    assert informer._pending_writes == {}
    assert informer.list_if_synced() is not None


@pytest.mark.parametrize("recreate", [False, True])
def test_delete_watch_before_rpc_return_keeps_lists_cached(persisted_fsb, monkeypatch, recreate):
    client, fake, service, sandbox_id = persisted_fsb
    k8s = service._cr_reader._client
    api = k8s._custom_objects_api
    url = f"/v1/sandboxes/{sandbox_id}"
    assert client.get(url).status_code == 200
    informer = k8s._lookup_informer("sandbox.fast.io", "v1alpha2", "sandboxes", "ns-1")
    assert informer._full_resync()
    delete = service._fastpath.delete_sandbox

    def delete_with_early_watch(namespace, name, *, expected_uid):
        deleted = deepcopy(fake.crs[(namespace, name)])
        delete(namespace, name, expected_uid=expected_uid)
        deleted["metadata"]["resourceVersion"] = "deleted"
        informer._handle_event({"type": "DELETED", "object": deleted})
        if recreate:
            replacement = deepcopy(deleted)
            replacement["metadata"].update(uid="new", resourceVersion="new-rv")
            fake.crs[(namespace, name)] = replacement
            informer._handle_event({"type": "ADDED", "object": replacement})

    monkeypatch.setattr(service._fastpath, "delete_sandbox", delete_with_early_watch)
    assert client.delete(url).status_code == 204
    lists_before = api.list_namespaced_custom_object.call_count
    if recreate:
        gets_before = api.get_namespaced_custom_object.call_count
        assert service.cr_reader.get("ns-1", sandbox_id)["metadata"]["uid"] == "new"
        assert api.get_namespaced_custom_object.call_count == gets_before
    expected_ids = [sandbox_id] if recreate else []
    assert [item["id"] for item in client.get("/v1/sandboxes").json()["items"]] == expected_ids
    inventory = FastSandboxInventory(service.cr_reader).snapshot("ns-1")
    assert [item.sandbox_id for item in inventory] == expected_ids
    assert api.list_namespaced_custom_object.call_count == lists_before
    assert sandbox_id not in informer._pending_writes


def test_delete_with_finalizer_keeps_lists_cached_after_deletion_timestamp(persisted_fsb):
    client, fake, service, sandbox_id = persisted_fsb
    k8s = service._cr_reader._client
    api = k8s._custom_objects_api
    url = f"/v1/sandboxes/{sandbox_id}"
    cr = fake.crs[("ns-1", sandbox_id)]
    cr["metadata"]["finalizers"] = ["sandbox.fast.io/cleanup"]
    assert client.get(url).status_code == 200
    informer = k8s._lookup_informer("sandbox.fast.io", "v1alpha2", "sandboxes", "ns-1")
    assert informer._full_resync()

    assert client.delete(url).status_code == 204
    assert informer.list_if_synced() is None
    wrong_uid = deepcopy(cr)
    wrong_uid["metadata"].update(uid="other-uid", resourceVersion="other-deletion")
    informer._handle_event({"type": "MODIFIED", "object": wrong_uid})
    assert informer.list_if_synced() is None

    informer._handle_event({"type": "MODIFIED", "object": deepcopy(cr)})
    lists_before = api.list_namespaced_custom_object.call_count
    for _ in range(3):
        items = client.get("/v1/sandboxes").json()["items"]
        assert items[0]["status"]["state"] == "Stopping"
    inventory = FastSandboxInventory(service.cr_reader)
    assert inventory.snapshot("ns-1")[0].state == "Stopping"
    assert api.list_namespaced_custom_object.call_count == lists_before

    informer._handle_event({"type": "DELETED", "object": fake.crs.pop(("ns-1", sandbox_id))})
    assert client.get("/v1/sandboxes").json()["items"] == []
    assert api.list_namespaced_custom_object.call_count == lists_before


@pytest.mark.parametrize("operation", ["create", "pause", "resume"])
def test_deletion_supersedes_pending_status_update(http_fsb, sample_sandbox_request, operation):
    client, fake, service = http_fsb
    assert client.get("/v1/sandboxes").status_code == 200
    informer = service._cr_reader._client._lookup_informer(
        "sandbox.fast.io", "v1alpha2", "sandboxes", "ns-1"
    )
    assert informer._full_resync()
    created = client.post("/v1/sandboxes", json={**sample_sandbox_request, "metadata": {}})
    assert created.status_code == 202, created.text
    sandbox_id = created.json()["id"]
    url = f"/v1/sandboxes/{sandbox_id}"
    cr = fake.crs[("ns-1", sandbox_id)]
    cr["metadata"]["finalizers"] = ["sandbox.fast.io/cleanup"]
    if operation != "create":
        informer._handle_event({"type": "ADDED", "object": deepcopy(cr)})
        assert client.post(f"{url}/{operation}").status_code == 202

    # Deletion can reach WATCH before /status catches up to the earlier write.
    cr["status"] = {}
    wrong_uid = deepcopy(cr)
    wrong_uid["metadata"].update(
        uid="other-uid", resourceVersion="other-deletion", deletionTimestamp="2026-01-01T00:00:00Z"
    )
    informer._handle_event({"type": "MODIFIED", "object": wrong_uid})
    assert informer.list_if_synced() is None

    assert client.delete(url).status_code == 204
    informer._handle_event({"type": "MODIFIED", "object": deepcopy(cr)})
    assert informer.get_if_synced(sandbox_id) == cr
    assert informer.list_if_synced() == [cr]
    assert client.get(url).json()["status"]["state"] == "Stopping"


@pytest.mark.parametrize("previous_state", ["Pausing", "Paused", "Publishing"])
def test_resume_waits_for_status_after_spec_watch_event(persisted_fsb, previous_state):
    client, fake, service, sandbox_id = persisted_fsb
    k8s = service._cr_reader._client
    api = k8s._custom_objects_api
    url = f"/v1/sandboxes/{sandbox_id}"
    cr = fake.crs[("ns-1", sandbox_id)]
    cr["spec"]["state"] = "Paused"
    cr["status"]["runtime"] = {"state": previous_state, "checkpoint": {"id": "checkpoint"}}
    previous_status = deepcopy(cr["status"])
    assert client.get(url).status_code == 200
    informer = k8s._lookup_informer("sandbox.fast.io", "v1alpha2", "sandboxes", "ns-1")
    assert informer._full_resync()

    assert client.post(url + "/resume").status_code == 202
    # WATCH sees the spec update before the separate status write.
    spec_only = deepcopy(cr)
    spec_only["metadata"]["resourceVersion"] = "2-spec"
    spec_only["status"] = previous_status
    informer._handle_event({"type": "MODIFIED", "object": spec_only})
    gets_before = api.get_namespaced_custom_object.call_count
    assert client.get(url).json()["status"]["state"] == "Resuming"
    assert api.get_namespaced_custom_object.call_count == gets_before + 1

    informer._handle_event({"type": "MODIFIED", "object": deepcopy(cr)})
    assert client.get(url).json()["status"]["state"] == "Resuming"
    assert api.get_namespaced_custom_object.call_count == gets_before + 1


@pytest.mark.parametrize(
    "state,reason",
    [
        ("Pausing", "ActionBindingInvalid"),
        ("Paused", "InvalidVolumes"),
        ("Publishing", "VolumesUnsupported"),
    ],
)
def test_resume_confirm_accepts_only_current_ready_rejections(persisted_fsb, state, reason):
    client, fake, service, sandbox_id = persisted_fsb
    url = f"/v1/sandboxes/{sandbox_id}"
    assert client.post(url + "/pause").status_code == 202
    informer = service._cr_reader._client._lookup_informer(
        "sandbox.fast.io", "v1alpha2", "sandboxes", "ns-1"
    )
    assert informer._full_resync()
    assert client.post(url + "/resume").status_code == 202
    resumed = fake.crs[("ns-1", sandbox_id)]
    generation = resumed["metadata"]["generation"]
    rejected = deepcopy(resumed)
    rejected["status"]["runtime"]["state"] = state
    condition = {
        "type": "Ready",
        "status": "False",
        "reason": reason,
        "observedGeneration": generation,
    }
    rejected["status"]["conditions"] = [condition]

    stale_conditions = (
        {"observedGeneration": generation - 1},
        {"reason": "RuntimeCreating"},
        {"status": "True"},
        {"type": "Suspended"},
    )
    for index, changes in enumerate(stale_conditions):
        stale = deepcopy(rejected)
        stale["metadata"]["resourceVersion"] = f"stale-{index}"
        stale["status"]["conditions"][0].update(changes)
        informer._handle_event({"type": "MODIFIED", "object": stale})
        assert informer.list_if_synced() is None

    rejected["metadata"]["resourceVersion"] = "rejected"
    informer._handle_event({"type": "MODIFIED", "object": rejected})
    assert informer.get_if_synced(sandbox_id) == rejected
    assert informer.list_if_synced() == [rejected]
    informer._handle_event({"type": "MODIFIED", "object": resumed})
    assert informer.list_if_synced() == [resumed]


@pytest.mark.parametrize(
    "stale_state,stale_observed_offset,runtime_state,expected",
    [
        ("Paused", 0, "Resuming", "Resuming"),
        ("Ready", -1, "Ready", "Running"),
        ("Pending", -1, "Pending", "Pending"),
        ("Creating", -1, "Creating", "Pending"),
    ],
)
def test_resume_confirm_accepts_watch_without_live_get(
    persisted_fsb, stale_state, stale_observed_offset, runtime_state, expected
):
    client, fake, service, sandbox_id = persisted_fsb
    k8s = service._cr_reader._client
    api = k8s._custom_objects_api
    url = f"/v1/sandboxes/{sandbox_id}"
    assert client.post(url + "/pause").status_code == 202
    informer = k8s._lookup_informer("sandbox.fast.io", "v1alpha2", "sandboxes", "ns-1")
    assert informer._full_resync()
    assert client.post(url + "/resume").status_code == 202
    cr = fake.crs[("ns-1", sandbox_id)]
    cr["status"]["runtime"]["state"] = runtime_state
    cr["status"]["conditions"][0]["observedGeneration"] = cr["metadata"]["generation"]

    stale = deepcopy(cr)
    stale["metadata"]["resourceVersion"] = "2-stale"
    stale["status"]["runtime"]["state"] = stale_state
    stale["status"]["observedGeneration"] = cr["metadata"]["generation"] + stale_observed_offset
    informer._handle_event({"type": "MODIFIED", "object": stale})
    assert informer.get_if_synced(sandbox_id) is None
    informer._handle_event({"type": "MODIFIED", "object": deepcopy(cr)})
    gets_before = api.get_namespaced_custom_object.call_count
    assert client.get(url).json()["status"]["state"] == expected
    assert api.get_namespaced_custom_object.call_count == gets_before
    assert informer.list_if_synced() == [cr]


def test_pause_waits_for_status_after_spec_watch_event(persisted_fsb):
    """PauseSandbox returns spec generation G+1 before controller patches /status."""
    client, fake, service, sandbox_id = persisted_fsb
    k8s = service._cr_reader._client
    api = k8s._custom_objects_api
    url = f"/v1/sandboxes/{sandbox_id}"
    previous_status = deepcopy(fake.crs[("ns-1", sandbox_id)]["status"])
    assert client.get(url).status_code == 200
    informer = k8s._lookup_informer("sandbox.fast.io", "v1alpha2", "sandboxes", "ns-1")
    assert informer._full_resync()

    assert client.post(url + "/pause").status_code == 202
    final_cr = deepcopy(fake.crs[("ns-1", sandbox_id)])

    # Spec-only event (generation=2, observedGeneration=1, runtime=Ready) maps to Pending
    # and must NOT satisfy _confirm_cr_pause or unblock the cache.
    spec_only = deepcopy(final_cr)
    spec_only["metadata"]["resourceVersion"] = "2-spec"
    spec_only["status"] = deepcopy(previous_status)
    fake.crs[("ns-1", sandbox_id)] = deepcopy(spec_only)
    informer._handle_event({"type": "MODIFIED", "object": deepcopy(spec_only)})
    assert informer.get_if_synced(sandbox_id) is None

    # A live GET / LIST while kube-apiserver still serves spec_only must NOT clear the barrier.
    gets_before = api.get_namespaced_custom_object.call_count
    assert client.get(url).json()["status"]["state"] == "Pending"
    assert api.get_namespaced_custom_object.call_count == gets_before + 1
    assert client.get("/v1/sandboxes").json()["items"][0]["status"]["state"] == "Pending"
    assert informer.get_if_synced(sandbox_id) is None

    # Once kube-apiserver receives /status, a live GET observes Pausing rather than stale Pending.
    fake.crs[("ns-1", sandbox_id)] = deepcopy(final_cr)
    assert client.get(url).json()["status"]["state"] == "Pausing"
    assert api.get_namespaced_custom_object.call_count == gets_before + 2

    # WATCH delivers the /status update -> subsequent GET is served from cache.
    informer._handle_event({"type": "MODIFIED", "object": deepcopy(final_cr)})
    assert client.get(url).json()["status"]["state"] == "Pausing"
    assert api.get_namespaced_custom_object.call_count == gets_before + 2


@pytest.mark.parametrize(
    "runtime_state,condition_type",
    [("Ready", "Suspended"), ("Pending", "Ready"), ("Creating", "Ready"), ("Unavailable", None)],
)
def test_pause_confirm_accepts_controller_outcomes(persisted_fsb, runtime_state, condition_type):
    client, fake, service, sandbox_id = persisted_fsb
    k8s = service._cr_reader._client
    url = f"/v1/sandboxes/{sandbox_id}"
    assert client.get(url).status_code == 200
    informer = k8s._lookup_informer("sandbox.fast.io", "v1alpha2", "sandboxes", "ns-1")
    assert informer._full_resync()
    assert client.post(url + "/pause").status_code == 202
    cr = fake.crs[("ns-1", sandbox_id)]
    generation = cr["metadata"]["generation"]
    cr["status"]["runtime"]["state"] = runtime_state
    if condition_type:
        # A Ready=True projection or a condition from the previous generation is insufficient.
        stale = deepcopy(cr)
        stale["metadata"]["resourceVersion"] = "stale"
        stale["status"]["conditions"] = [
            {"type": "Ready", "status": "True", "observedGeneration": generation},
            {"type": "Suspended", "status": "False", "observedGeneration": generation - 1},
        ]
        informer._handle_event({"type": "MODIFIED", "object": stale})
        assert informer.get_if_synced(sandbox_id) is None
        cr["status"]["conditions"] = [
            {"type": condition_type, "status": "False", "observedGeneration": generation}
        ]

    informer._handle_event({"type": "MODIFIED", "object": deepcopy(cr)})
    assert informer.get_if_synced(sandbox_id) == cr
    assert informer.list_if_synced() == [cr]


@pytest.mark.parametrize("already_state", ["Paused", "Publishing"])
def test_pause_confirm_require_paused_waits_for_post_pause_status(persisted_fsb, already_state):
    """Idempotent pause on Paused/Publishing requires observedGeneration and post-pause state."""
    client, fake, service, sandbox_id = persisted_fsb
    k8s = service._cr_reader._client
    api = k8s._custom_objects_api
    url = f"/v1/sandboxes/{sandbox_id}"
    cr = fake.crs[("ns-1", sandbox_id)]
    cr["status"]["runtime"] = {"state": already_state, "checkpoint": {"id": "ckpt"}}
    assert client.get(url).status_code == 200
    informer = k8s._lookup_informer("sandbox.fast.io", "v1alpha2", "sandboxes", "ns-1")
    assert informer._full_resync()

    assert client.post(url + "/pause").status_code == 202
    target_cr = deepcopy(fake.crs[("ns-1", sandbox_id)])
    target_gen = target_cr["metadata"]["generation"]

    # Older observedGeneration is rejected even if runtime.state is already Paused/Publishing.
    stale_observed = deepcopy(target_cr)
    stale_observed["metadata"]["resourceVersion"] = "2-stale-obs"
    stale_observed["status"]["observedGeneration"] = target_gen - 1
    informer._handle_event({"type": "MODIFIED", "object": stale_observed})
    assert informer.get_if_synced(sandbox_id) is None

    # Observed target_gen with Pausing is still rejected when require_paused is True.
    still_pausing = deepcopy(target_cr)
    still_pausing["metadata"]["resourceVersion"] = "2-pausing"
    still_pausing["status"]["runtime"]["state"] = "Pausing"
    still_pausing["status"]["conditions"] = [
        {"type": "Suspended", "status": "False", "observedGeneration": target_gen}
    ]
    informer._handle_event({"type": "MODIFIED", "object": still_pausing})
    assert informer.get_if_synced(sandbox_id) is None

    # Observed target_gen with Paused/Publishing confirms without a live GET.
    informer._handle_event({"type": "MODIFIED", "object": target_cr})
    gets_before = api.get_namespaced_custom_object.call_count
    assert client.get(url).json()["status"]["state"] == "Paused"
    assert api.get_namespaced_custom_object.call_count == gets_before


def test_intermediate_live_reads_do_not_drop_confirm_barrier_on_create_and_resume(
    persisted_fsb, monkeypatch
):
    """Live GET/LIST reading intermediate spec-only CRs must not clear create/resume confirm."""
    client, fake, service, sbx_a = persisted_fsb
    k8s = service._cr_reader._client
    api = k8s._custom_objects_api
    monkeypatch.setattr(WorkloadInformer, "start", lambda self: None)

    assert client.get(f"/v1/sandboxes/{sbx_a}").status_code == 200
    informer = k8s._lookup_informer("sandbox.fast.io", "v1alpha2", "sandboxes", "ns-1")
    assert informer._full_resync() is True

    # 1. Create returning Running before CR /status lands on kube-apiserver.
    sbx_b = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
        },
    ).json()["id"]
    ready_cr = deepcopy(fake.crs[("ns-1", sbx_b)])
    ready_cr["metadata"]["resourceVersion"] = "2-ready"
    pending_cr = deepcopy(ready_cr)
    pending_cr["metadata"]["resourceVersion"] = "1-pending"
    pending_cr["status"] = {"observedGeneration": 1, "runtime": {"state": "Starting"}}
    fake.crs[("ns-1", sbx_b)] = deepcopy(pending_cr)
    informer._handle_event({"type": "ADDED", "object": deepcopy(pending_cr)})

    # Live GET and LIST seeing 1-pending must NOT drop the create confirm barrier.
    assert client.get(f"/v1/sandboxes/{sbx_b}").json()["status"]["state"] == "Pending"
    assert FastSandboxInventory(service.cr_reader).snapshot("ns-1")
    assert informer.get_if_synced(sbx_b) is None

    # Once apiserver updates /status to Ready, live GET sees Running (not stale cached Pending).
    fake.crs[("ns-1", sbx_b)] = deepcopy(ready_cr)
    assert client.get(f"/v1/sandboxes/{sbx_b}").json()["status"]["state"] == "Running"
    informer._handle_event({"type": "MODIFIED", "object": deepcopy(ready_cr)})
    gets_after_create = api.get_namespaced_custom_object.call_count
    assert client.get(f"/v1/sandboxes/{sbx_b}").json()["status"]["state"] == "Running"
    assert api.get_namespaced_custom_object.call_count == gets_after_create

    # 2. Resume returning before controller's separate /status write lands on kube-apiserver.
    cr = fake.crs[("ns-1", sbx_b)]
    cr["spec"]["state"] = "Paused"
    cr["status"]["runtime"] = {"state": "Paused", "checkpoint": {"id": "ckpt"}}
    paused_status = deepcopy(cr["status"])
    informer._handle_event({"type": "MODIFIED", "object": deepcopy(cr)})

    assert client.post(f"/v1/sandboxes/{sbx_b}/resume").status_code == 202
    resuming_cr = deepcopy(fake.crs[("ns-1", sbx_b)])
    spec_only = deepcopy(resuming_cr)
    spec_only["metadata"]["resourceVersion"] = "3-spec"
    spec_only["status"] = deepcopy(paused_status)
    fake.crs[("ns-1", sbx_b)] = deepcopy(spec_only)
    informer._handle_event({"type": "MODIFIED", "object": deepcopy(spec_only)})

    # Intermediate live GET and LIST must keep the resume confirm barrier intact.
    assert client.get(f"/v1/sandboxes/{sbx_b}").json()["status"]["state"] == "Paused"
    assert client.get("/v1/sandboxes").status_code == 200
    assert informer.get_if_synced(sbx_b) is None

    # Once apiserver writes /status=Resuming, live GET sees Resuming instead of stale Paused.
    fake.crs[("ns-1", sbx_b)] = deepcopy(resuming_cr)
    assert client.get(f"/v1/sandboxes/{sbx_b}").json()["status"]["state"] == "Resuming"
    informer._handle_event({"type": "MODIFIED", "object": deepcopy(resuming_cr)})
    gets_after_resume = api.get_namespaced_custom_object.call_count
    assert client.get(f"/v1/sandboxes/{sbx_b}").json()["status"]["state"] == "Resuming"
    assert api.get_namespaced_custom_object.call_count == gets_after_resume


def test_failed_delete_recovers_cache_on_subsequent_live_read(persisted_fsb, monkeypatch):
    """A live GET/LIST can resolve an uncertain or failed FastPath delete."""
    client, fake, service, sbx_a = persisted_fsb
    k8s = service._cr_reader._client
    api = k8s._custom_objects_api
    monkeypatch.setattr(WorkloadInformer, "start", lambda self: None)

    sbx_b = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
        },
    ).json()["id"]
    assert client.get(f"/v1/sandboxes/{sbx_a}").status_code == 200
    informer = k8s._lookup_informer("sandbox.fast.io", "v1alpha2", "sandboxes", "ns-1")
    assert informer._full_resync() is True

    monkeypatch.setattr(
        service._fastpath,
        "delete_sandbox",
        Mock(side_effect=FastPathUnavailable("UNAVAILABLE", "transient error")),
    )

    # Failed delete before persistence: untouched sbx_a stays cached, sbx_b and lists go live.
    assert client.delete(f"/v1/sandboxes/{sbx_b}").status_code == 503
    assert informer._has_synced is True
    assert informer._invalidation_generation == 0
    assert informer.get_if_synced(sbx_a) is not None
    assert informer.get_if_synced(sbx_b) is None
    assert informer.list_if_synced() is None

    # One live LIST observes sbx_b still at its cached resourceVersion and clears the barrier.
    lists_before = api.list_namespaced_custom_object.call_count
    assert client.get("/v1/sandboxes").status_code == 200
    assert api.list_namespaced_custom_object.call_count == lists_before + 1
    assert informer._pending_writes == {}
    assert informer.list_if_synced() is not None
    assert informer.get_if_synced(sbx_b) is not None
    # Subsequent list is served from cache.
    assert client.get("/v1/sandboxes").status_code == 200
    assert api.list_namespaced_custom_object.call_count == lists_before + 1

    # Same recovery via a single live GET.
    assert client.delete(f"/v1/sandboxes/{sbx_b}").status_code == 503
    assert informer.list_if_synced() is None
    assert client.get(f"/v1/sandboxes/{sbx_b}").status_code == 200
    assert informer._pending_writes == {}
    assert informer.list_if_synced() is not None


def test_uncertain_failed_delete_that_persisted_resolves_to_deleted(persisted_fsb, monkeypatch):
    """A live 404 marks the target UID absent after a timed-out delete."""
    client, fake, service, sbx_a = persisted_fsb
    k8s = service._cr_reader._client
    monkeypatch.setattr(WorkloadInformer, "start", lambda self: None)

    sbx_b = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
        },
    ).json()["id"]
    assert client.get(f"/v1/sandboxes/{sbx_a}").status_code == 200
    informer = k8s._lookup_informer("sandbox.fast.io", "v1alpha2", "sandboxes", "ns-1")
    assert informer._full_resync() is True

    deleted_cr = deepcopy(fake.crs[("ns-1", sbx_b)])

    def delete_then_timeout(namespace, name, *, expected_uid=""):
        fake.crs.pop((namespace, name), None)
        fake.sandboxes.pop((namespace, name), None)
        raise FastPathUnavailable("DEADLINE_EXCEEDED", "rpc timed out after delete")

    monkeypatch.setattr(service._fastpath, "delete_sandbox", delete_then_timeout)

    assert client.delete(f"/v1/sandboxes/{sbx_b}").status_code == 503
    assert client.get(f"/v1/sandboxes/{sbx_b}").status_code == 404
    assert informer.get_if_synced(sbx_a) is not None
    # Still cached until WATCH DELETED arrives, so list_if_synced stays conservative.
    assert informer.list_if_synced() is None

    informer._handle_event({"type": "DELETED", "object": deleted_cr})
    assert informer._pending_writes == {}
    assert informer.list_if_synced() is not None


def test_missing_rollback_does_not_release_recreated_sandbox_delete(persisted_fsb, monkeypatch):
    client, fake, service, sandbox_id = persisted_fsb
    k8s = service._cr_reader._client
    assert client.get(f"/v1/sandboxes/{sandbox_id}").status_code == 200
    informer = k8s._lookup_informer("sandbox.fast.io", "v1alpha2", "sandboxes", "ns-1")
    assert informer._full_resync()
    old = fake.crs[("ns-1", sandbox_id)]

    async def not_found(namespace, name, *, expected_uid):
        assert not expected_uid
        raise FastPathNotFound("NOT_FOUND", "already deleted")

    monkeypatch.setattr(service._fastpath, "delete_sandbox_async", not_found)
    asyncio.run(service._rollback_create_intent("ns-1", sandbox_id))
    new = deepcopy(old)
    new["metadata"].update(uid="replacement", resourceVersion="created")
    service.cr_reader.track_external_write(
        "ns-1", sandbox_id, expected_uid="replacement", confirm=lambda cr: True
    )
    asyncio.run(service._rollback_create_intent("ns-1", sandbox_id))

    informer._handle_event({"type": "DELETED", "object": old})
    assert informer.list_if_synced() is None
    informer._handle_event({"type": "ADDED", "object": new})
    assert informer.get_if_synced(sandbox_id) is None
    assert informer.list_if_synced() is None
    informer._handle_event({"type": "DELETED", "object": new})
    assert informer.list_if_synced() == []
    assert informer._pending_writes == {}


@pytest.mark.parametrize("delete_failed", [True, False])
def test_create_rollback_recovers_cache_on_live_read(persisted_fsb, monkeypatch, delete_failed):
    """An unacknowledged create can still be finalizing after rollback succeeds."""
    client, fake, service, sbx_a = persisted_fsb
    k8s = service._cr_reader._client
    monkeypatch.setattr(WorkloadInformer, "start", lambda self: None)

    assert client.get(f"/v1/sandboxes/{sbx_a}").status_code == 200
    informer = k8s._lookup_informer("sandbox.fast.io", "v1alpha2", "sandboxes", "ns-1")
    assert informer._full_resync() is True

    async def delete_async(namespace, name, *, expected_uid):
        assert expected_uid == ""
        if delete_failed:
            raise FastPathUnavailable("UNAVAILABLE", "rollback failed")
        cr = fake.crs[(namespace, name)]
        cr["metadata"]["deletionTimestamp"] = datetime.now(timezone.utc).isoformat()
        cr["metadata"]["resourceVersion"] = "deleting"
        informer._handle_event({"type": "MODIFIED", "object": deepcopy(cr)})

    monkeypatch.setattr(service._fastpath, "delete_sandbox_async", delete_async)
    asyncio.run(service._rollback_create_intent("ns-1", sbx_a))

    assert informer.get_if_synced(sbx_a) is None
    assert informer.list_if_synced() is None
    expected = "Running" if delete_failed else "Stopping"
    assert client.get(f"/v1/sandboxes/{sbx_a}").json()["status"]["state"] == expected
    assert informer._pending_writes == {}
    assert informer.list_if_synced() is not None


def test_stale_ready_generation_is_not_running(persisted_fsb):
    client, fake, _, sandbox_id = persisted_fsb
    cr = fake.crs[("ns-1", sandbox_id)]
    cr["metadata"]["generation"] = 2
    assert client.get(f"/v1/sandboxes/{sandbox_id}").json()["status"]["state"] == "Pending"


def test_delete_uses_cr_identity_when_runtime_observation_is_gone(persisted_fsb):
    client, fake, _, sandbox_id = persisted_fsb
    uid = fake.crs[("ns-1", sandbox_id)]["metadata"]["uid"]
    fake.get_error_by_namespace["ns-1"] = grpc.StatusCode.UNAVAILABLE
    url = f"/v1/sandboxes/{sandbox_id}"
    assert client.delete(url).status_code == 204
    assert fake.last_delete.sandbox.expected_uid == uid
    assert client.delete(url).status_code == 404


def test_upstream_proxy_config_rejects_network_policy_create(http_fsb):
    client, fake, service = http_fsb
    service._app_config.egress = EgressConfig(
        image="opensandbox/egress:v1.1.7",
        mode=EGRESS_MODE_DNS_NFT,
        upstream_proxy=EgressUpstreamProxyConfig(url="http://proxy.local:3128"),
    )

    response = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
            "networkPolicy": {"defaultAction": "deny", "egress": []},
        },
    )

    assert response.status_code == 400
    assert response.json()["detail"]["code"] == "SANDBOX::INVALID_PARAMETER"
    assert "egress.upstream_proxy" in response.json()["detail"]["message"]
    assert fake.last_create is None


def test_upstream_proxy_config_rejects_network_policy_mutation(persisted_fsb):
    client, fake, service, sandbox_id = persisted_fsb
    service._app_config.egress = EgressConfig(
        image="opensandbox/egress:v1.1.7",
        mode=EGRESS_MODE_DNS_NFT,
        upstream_proxy=EgressUpstreamProxyConfig(url="http://proxy.local:3128"),
    )

    response = client.patch(
        f"/v1/sandboxes/{sandbox_id}/networkpolicy",
        json=[{"action": "deny", "target": "a.com"}],
    )

    assert response.status_code == 400
    assert response.json()["detail"]["code"] == "SANDBOX::INVALID_PARAMETER"
    assert fake.last_update is None


def test_upstream_proxy_config_allows_delete_network_policy_rules(persisted_fsb):
    client, fake, service, sandbox_id = persisted_fsb
    service._app_config.egress = EgressConfig(
        image="opensandbox/egress:v1.1.7",
        mode=EGRESS_MODE_DNS_NFT,
        upstream_proxy=EgressUpstreamProxyConfig(url="http://proxy.local:3128"),
    )
    url = f"/v1/sandboxes/{sandbox_id}/networkpolicy"

    # Deleting rules stays available: teardown is not chaining-sensitive.
    response = client.request("DELETE", url, json=["a.com"])

    assert response.status_code == 200
    assert fake.last_relay is not None and fake.last_relay.path.startswith("/policy/")


def test_create_without_network_policy_still_registers_egress_binding(persisted_fsb):
    """Every fsb sandbox registers an egress subject at create — the relay
    surfaces (/policy/{uid}, /vault/{uid}) attach to it. A sandbox created
    without a networkPolicy seeds default-deny and can adopt a policy later
    through the relay."""
    client, fake, _, sandbox_id = persisted_fsb
    url = f"/v1/sandboxes/{sandbox_id}/networkpolicy"

    # The create-time binding seeded a no-op default-allow record: GET
    # serves it, and the CR carries the egress binding.
    assert client.get(url).json()["policy"] == {"defaultAction": "allow", "egress": []}
    cr = fake.crs[("ns-1", sandbox_id)]
    bindings = cr["spec"]["actionBindings"]
    assert [b["handler"] for b in bindings] == ["egress"]
    assert json.loads(bindings[0]["input"]) == {"defaultAction": "allow", "egress": []}

    policy = {"defaultAction": "allow", "egress": [{"action": "allow", "target": "a.com"}]}
    response = client.patch(url, json=[{"action": "allow", "target": "a.com"}])
    assert response.status_code == 200
    assert response.json()["policy"] == policy
    assert client.get(url).json()["policy"] == policy
    # The CR binding input stays the create-time bootstrap.
    assert json.loads(cr["spec"]["actionBindings"][0]["input"]) == {
        "defaultAction": "allow",
        "egress": [],
    }


def test_upstream_proxy_config_allows_create_without_network_policy(http_fsb):
    client, fake, service = http_fsb
    service._app_config.egress = EgressConfig(
        image="opensandbox/egress:v1.1.7",
        mode=EGRESS_MODE_DNS_NFT,
        upstream_proxy=EgressUpstreamProxyConfig(url="http://proxy.local:3128"),
    )

    response = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
        },
    )

    assert response.status_code == 202
    assert fake.last_create is not None


def test_http_policy_patch_relays_and_leaves_bindings_untouched(persisted_fsb):
    """Runtime policy changes ride the handler relay: the CRD binding input is
    the create-time bootstrap only, and a relay PATCH never rewrites it. Full
    policy replacement via PUT is not exposed."""
    client, fake, _, sandbox_id = persisted_fsb
    url = f"/v1/sandboxes/{sandbox_id}/networkpolicy"
    assert client.put(url, json={"defaultAction": "allow", "egress": []}).status_code == 405
    # The create-time egress binding seeds the record (a no-op
    # default-allow for a create without networkPolicy).
    assert client.get(url).json()["policy"] == {"defaultAction": "allow", "egress": []}
    bindings_before = [
        {"handler": "audit", "input": '{"enabled":true}'},
        {"handler": "egress", "input": '{"defaultAction":"deny"}'},
    ]
    cr = fake.crs[("ns-1", sandbox_id)]
    cr["spec"]["actionBindings"] = bindings_before

    policy = {"defaultAction": "allow", "egress": [{"action": "allow", "target": "a.com"}]}
    response = client.patch(url, json=[{"action": "allow", "target": "a.com"}])
    assert response.status_code == 200
    assert response.json()["policy"] == policy
    assert client.get(url).json()["policy"] == policy

    # The CRD binding input is untouched: the relay owned the change.
    assert cr["spec"]["actionBindings"] == bindings_before
    assert fake.last_update is None

    # The relayed policy is the record: the (stale) binding input never
    # resurfaces through a read.
    cr["spec"]["actionBindings"][1]["input"] = '{"defaultAction":"deny","egress":[{"action":"allow","target":"stale.com"}]}'
    assert client.get(url).json()["policy"] == policy


def test_http_policy_patch_and_delete_match_sidecar_semantics(persisted_fsb):
    client, fake, _, sandbox_id = persisted_fsb
    url = f"/v1/sandboxes/{sandbox_id}/networkpolicy"
    client.patch(url, json=[
        {"action": "deny", "target": "a.com"},
        {"action": "allow", "target": "b.com"},
    ])

    # PATCH: single-hop fast path replaces same-target in place, first-wins,
    # others kept, defaultAction preserved (no prior GET round-trip).
    fake.relay_history.clear()
    patched = client.patch(url, json=[
        {"action": "allow", "target": "a.com"},
        {"action": "deny", "target": "c.com"},
        {"action": "allow", "target": "c.com"},
    ])
    assert patched.status_code == 200
    assert [r.method for r in fake.relay_history] == ["PATCH"]
    assert patched.json()["policy"] == {
        "defaultAction": "allow",
        "egress": [
            {"action": "allow", "target": "a.com"},
            {"action": "allow", "target": "b.com"},
            {"action": "deny", "target": "c.com"},
        ],
    }

    # DELETE: idempotent by target in a single PATCH hop, defaultAction preserved.
    fake.relay_history.clear()
    deleted = client.request("DELETE", url, json=["a.com", "missing.com"])
    assert deleted.status_code == 200
    assert [r.method for r in fake.relay_history] == ["PATCH"]
    assert deleted.json()["policy"] == {
        "defaultAction": "allow",
        "egress": [
            {"action": "allow", "target": "b.com"},
            {"action": "deny", "target": "c.com"},
        ],
    }
    assert client.request("DELETE", url, json=["a.com"]).status_code == 200

    # Fallback path: when an older egress handler answers 405 to PATCH, the
    # relay transparently degrades to GET → merge → PUT(expectedRevision) and
    # keeps conflict protection (412 remapped to 409).
    from opensandbox_server.services.fast_sandbox import policy_relay as policy_relay_module

    real_get_full = policy_relay_module._relay_get_full

    def racy_get_full(service, sid):
        state = real_get_full(service, sid)
        fake.policy_records[sid]["revision"] += 1
        return state

    policy_before = deepcopy(fake.policy_records[sandbox_id]["policy"])
    revision_before = fake.policy_records[sandbox_id]["revision"]
    fake.support_policy_patch = False
    policy_relay_module._relay_get_full = racy_get_full
    try:
        response = client.patch(url, json=[{"action": "deny", "ports": [25, 587]}])
    finally:
        policy_relay_module._relay_get_full = real_get_full
    assert response.status_code == 409
    assert fake.last_relay.method == "PUT"
    payload = json.loads(fake.last_relay.payload)
    assert payload["expectedRevision"] == revision_before
    assert payload["policy"]["egress"][-1] == {"action": "deny", "target": "", "ports": [25, 587]}
    assert fake.policy_records[sandbox_id]["policy"] == policy_before

    # Successful 405 fallback on both PATCH and DELETE rules against an older egress handler.
    try:
        fake.relay_history.clear()
        fb_patch = client.patch(url, json=[{"action": "deny", "target": "d.com"}])
        assert fb_patch.status_code == 200
        assert [r.method for r in fake.relay_history] == ["PATCH", "GET", "PUT"]
        assert fb_patch.json()["policy"]["egress"][-1] == {"action": "deny", "target": "d.com"}

        fake.relay_history.clear()
        fb_del = client.request("DELETE", url, json=["d.com"])
        assert fb_del.status_code == 200
        assert [r.method for r in fake.relay_history] == ["PATCH", "GET", "PUT"]
        assert all(r["target"] != "d.com" for r in fb_del.json()["policy"]["egress"])
    finally:
        fake.support_policy_patch = True


def test_policy_rejects_invalid_input_and_other_tenant(persisted_fsb):
    client, fake, _, sandbox_id = persisted_fsb
    url = f"/v1/sandboxes/{sandbox_id}/networkpolicy"
    assert client.put(url, json={"defaultAction": "allow"}).status_code == 405
    # rule action is validated by the fsb service (400); a blank target is
    # rejected earlier by the NetworkRule schema (422).
    assert client.patch(url, json=[{"action": "invalid", "target": "a.com"}]).status_code == 400
    assert client.patch(url, json=[{"action": "allow", "target": " "}]).status_code == 422
    assert fake.last_update is None
    previous = get_current_tenant()
    try:
        set_current_tenant(TenantEntry(name="empty", namespace="empty"))
        assert client.get(url).status_code == 404
        assert client.patch(url, json=[{"action": "deny", "target": "a.com"}]).status_code == 404
        assert fake.last_update is None
    finally:
        set_current_tenant(previous)


def test_http_create_port_scopes_roundtrip_through_egress_binding(http_fsb):
    client, fake, _ = http_fsb
    policy = {
        "defaultAction": "deny",
        "egress": [
            {"action": "deny", "ports": [25, 587]},
            {"action": "allow", "target": "10.0.0.0/24", "ports": [443, 80]},
            {"action": "allow", "target": "Example.COM"},
        ],
    }
    response = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
            "networkPolicy": policy,
        },
    )
    assert response.status_code == 202
    sandbox_id = response.json()["id"]
    expected = deepcopy(policy)
    expected["egress"][0]["target"] = ""
    assert len(fake.last_create.action_bindings) == 1
    binding = fake.last_create.action_bindings[0]
    assert binding.handler == "egress"
    assert json.loads(binding.input) == expected
    assert fake.policy_records[sandbox_id]["policy"] == expected
    assert client.get(f"/v1/sandboxes/{sandbox_id}/networkpolicy").json() == {
        "status": "ok", "mode": "enforcing", "policy": expected,
    }


@pytest.mark.parametrize("default_action", ["allow", "deny"])
def test_policy_supports_port_scoped_rules(http_fsb, default_action):
    client, fake, _ = http_fsb
    policy = {
        "defaultAction": default_action,
        "egress": [
            {"action": "deny", "ports": [25, 587]},
            {"action": "allow", "target": "", "ports": [443]},
            {"action": "deny", "target": "10.0.0.5"},
            {"action": "deny", "target": "10.0.0.5", "ports": [443, 80]},
            {"action": "allow", "target": "10.0.0.5", "ports": [22]},
            {"action": "allow", "target": "10.0.0.0/24", "ports": [8080]},
            {"action": "allow", "target": "2001:db8::5", "ports": [8443]},
            {"action": "deny", "target": "Example.COM"},
        ],
    }
    created = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
            "networkPolicy": policy,
        },
    )
    assert created.status_code == 202
    sandbox_id = created.json()["id"]
    url = f"/v1/sandboxes/{sandbox_id}/networkpolicy"
    bindings_before = deepcopy(fake.crs[("ns-1", sandbox_id)]["spec"]["actionBindings"])
    expected = deepcopy(policy)
    expected["egress"][0]["target"] = ""
    assert client.get(url).json()["policy"] == expected

    # Same sorted ports replace one scope; neither portless nor other port
    # sets are evicted. The first incoming rule wins, retaining its port order.
    patched = client.patch(url, json=[
        {"action": "allow", "target": "10.0.0.5", "ports": [80, 443]},
        {"action": "deny", "target": "10.0.0.5", "ports": [443, 80]},
        {"action": "allow", "ports": [587, 25]},
        {"action": "deny", "target": "", "ports": [25, 587]},
        {"action": "allow", "target": "example.com"},
        {"action": "deny", "target": "EXAMPLE.COM"},
        {"action": "deny", "ports": [3306]},
    ])
    expected["egress"][0] = {"action": "allow", "target": "", "ports": [587, 25]}
    expected["egress"][3] = {"action": "allow", "target": "10.0.0.5", "ports": [80, 443]}
    expected["egress"][7] = {"action": "allow", "target": "example.com"}
    expected["egress"].append({"action": "deny", "target": "", "ports": [3306]})
    assert patched.status_code == 200
    assert patched.json()["policy"] == expected
    assert fake.last_relay.method == "PATCH"
    assert fake.policy_records[sandbox_id] == {"revision": 2, "policy": expected}
    assert client.get(url).json() == patched.json()

    # A missing target does not implicitly remove port-only rules.
    assert client.request("DELETE", url, json=["missing.com"]).json()["policy"] == expected
    deleted = client.request("DELETE", url, json=["", " EXAMPLE.COM "])
    expected["egress"] = [r for r in expected["egress"] if r["target"] not in ("", "example.com")]
    assert deleted.status_code == 200
    assert deleted.json()["policy"] == expected
    assert client.get(url).json() == deleted.json()
    assert client.request("DELETE", url, json=[""]).json()["policy"] == expected

    # Target deletion removes both portless and port-scoped IP rules.
    deleted_ip = client.request("DELETE", url, json=["10.0.0.5"])
    expected["egress"] = [r for r in expected["egress"] if r["target"] != "10.0.0.5"]
    assert deleted_ip.status_code == 200
    assert deleted_ip.json()["policy"] == expected
    assert client.get(url).json() == deleted_ip.json()
    assert fake.last_update is None
    assert fake.crs[("ns-1", sandbox_id)]["spec"]["actionBindings"] == bindings_before


@pytest.mark.parametrize("method", ["CREATE", "PATCH"])
@pytest.mark.parametrize(
    "rule",
    [
        {"action": "deny", "ports": []},
        {"action": "deny", "ports": [0]},
        {"action": "deny", "ports": [65536]},
        {"action": "deny", "ports": [80, 80]},
        {"action": "deny", "ports": list(range(1, 258))},
        {"action": "allow", "target": "example.com", "ports": [443]},
        {"action": "allow", "target": "*.example.com", "ports": [443]},
    ],
    ids=["empty", "too-low", "too-high", "duplicate", "too-many", "domain", "wildcard"],
)
def test_policy_invalid_ports_rejected_before_write(persisted_fsb, method, rule):
    client, fake, _, sandbox_id = persisted_fsb
    url = f"/v1/sandboxes/{sandbox_id}/networkpolicy"
    records_before = deepcopy(fake.policy_records)
    create_before = fake.last_create
    if method == "CREATE":
        response = client.post(
            "/v1/sandboxes",
            json={
                "image": {"uri": "python:3.11"},
                "entrypoint": ["python"],
                "timeout": 3600,
                "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
                "networkPolicy": {"egress": [rule]},
            },
        )
    else:
        response = client.patch(url, json=[rule])

    assert response.status_code == 422
    assert fake.last_create is create_before
    assert fake.last_relay is None
    assert fake.last_update is None
    assert fake.policy_records == records_before


def test_legacy_policy_route_preserves_body_for_existing_proxy(http_fsb, monkeypatch):
    from starlette.responses import JSONResponse

    client, _, _ = http_fsb

    async def proxy(request, sandbox_id, port, path, **kwargs):
        assert (sandbox_id, port, path) == ("legacy-id", 18080, "policy")
        body = b"".join([part async for part in request.stream()])
        return JSONResponse(json.loads(body) if body else {"status": "ok"})

    monkeypatch.setattr(network_policy, "_proxy_http_request", proxy)
    assert client.get("/v1/sandboxes/legacy-id/networkpolicy").json() == {"status": "ok"}
    rules = [{"action": "allow", "target": "example.com"}]
    assert client.patch("/v1/sandboxes/legacy-id/networkpolicy", json=rules).json() == rules


@pytest.mark.parametrize(
    "k8s_namespace,expected_namespace",
    [
        ("legacy", "legacy"),
        (None, "default"),
    ],
)
def test_kubernetes_configuration_automatically_composes_fsb(
    persisted_fsb, k8s_namespace, expected_namespace
):
    _, _, fsb, _ = persisted_fsb
    config = fsb._app_config.model_copy(
        update={
            "runtime": RuntimeConfig(type="kubernetes", execd_image="execd:test"),
            "kubernetes": KubernetesRuntimeConfig(namespace=k8s_namespace),
        }
    )
    with patch("opensandbox_server.services.factory.KubernetesSandboxService") as constructor:
        constructor.return_value.k8s_client = fsb._cr_reader._client
        service = create_sandbox_service(config=config)
    try:
        assert isinstance(service, CompositeSandboxService)
        assert service._fsb._resolve_namespace() == expected_namespace
        assert service._fsb._cr_reader._client is constructor.return_value.k8s_client
    finally:
        service.close()


def test_mixed_list_globally_filters_sorts_and_pages(persisted_fsb, monkeypatch):
    client, fake, fsb, sandbox_id = persisted_fsb
    base = fsb.get_sandbox(sandbox_id)
    cr = fake.crs[("ns-1", sandbox_id)]
    cr["metadata"]["creationTimestamp"] = "2026-01-02T00:00:00Z"
    legacy = Mock(spec=KubernetesSandboxService)
    legacy.list_sandbox_objects.return_value = [
        base.model_copy(
            update={"id": "legacy-new", "created_at": datetime(2026, 1, 3, tzinfo=timezone.utc)}
        ),
        base.model_copy(
            update={"id": "legacy-tie", "created_at": datetime(2026, 1, 2, tzinfo=timezone.utc)}
        ),
        base.model_copy(update={"id": "legacy-filtered", "metadata": {"team": "other"}}),
    ]
    monkeypatch.setattr(lifecycle, "sandbox_service", CompositeSandboxService(legacy, fsb))
    params = {"pageSize": 2, "metadata": "team=agents", "state": "Running"}
    first = client.get("/v1/sandboxes", params=params).json()
    second = client.get("/v1/sandboxes", params={**params, "page": 2}).json()
    assert [item["id"] for item in first["items"]] == ["legacy-new", sandbox_id]
    assert [item["id"] for item in second["items"]] == ["legacy-tie"]
    assert first["pagination"]["totalItems"] == second["pagination"]["totalItems"] == 3
    assert first["pagination"]["hasNextPage"] is True
    assert second["pagination"]["hasNextPage"] is False

    legacy.get_sandbox.return_value = base.model_copy(update={"id": "legacy-new"})
    assert client.get("/v1/sandboxes/legacy-new").status_code == 200
    assert client.get("/v1/sandboxes/fsb-missing").status_code == 404
    legacy.get_sandbox.assert_called_once_with("legacy-new")


@pytest.mark.parametrize(
    "failure,expected", [("list404", 200), ("legacy", 503)]
)
def test_mixed_list_never_hides_a_backend_failure(persisted_fsb, monkeypatch, failure, expected):
    client, _, fsb, sandbox_id = persisted_fsb
    legacy = Mock(spec=KubernetesSandboxService)
    legacy.list_sandbox_objects.return_value = [
        fsb.get_sandbox(sandbox_id).model_copy(update={"id": "legacy"})
    ]
    api = fsb._cr_reader._client.get_custom_objects_api()
    if failure == "list404":
        api.list_namespaced_custom_object.side_effect = ApiException(status=404)
    else:
        legacy.list_sandbox_objects.side_effect = ApiException(status=503)
    monkeypatch.setattr(lifecycle, "sandbox_service", CompositeSandboxService(legacy, fsb))
    response = client.get("/v1/sandboxes")
    assert response.status_code == expected
    if expected == 200:
        listed_ids = [item["id"] for item in response.json()["items"]]
        assert "legacy" in listed_ids
        if failure == "list404":
            assert not [i for i in listed_ids if i.startswith("fsb-")]


@pytest.mark.asyncio
async def test_mixed_create_keeps_legacy_semantics(persisted_fsb):
    _, _, fsb, _ = persisted_fsb
    legacy = Mock(spec=KubernetesSandboxService)
    service = CompositeSandboxService(legacy, fsb)
    request = Mock(template_id=None)
    assert await service.create_sandbox(request) is legacy.create_sandbox.return_value
    legacy.create_sandbox.assert_awaited_once_with(request)


@pytest.mark.parametrize(
    "delta_seconds",
    [-600, 0, 600, 10800],
    ids=["shorten", "unchanged", "extend", "above-create-limit"],
)
def test_http_renew_sets_future_timestamp_without_create_limit(http_fsb, delta_seconds):
    client, fake, _ = http_fsb
    response = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python"],
            "timeout": 1800,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
        },
    )
    assert response.status_code == 202
    sandbox_id = response.json()["id"]
    cr = fake.crs[("ns-1", sandbox_id)]
    current_expiration = datetime.fromisoformat(cr["spec"]["expireTime"])
    new_expiration = current_expiration + timedelta(seconds=delta_seconds)

    renewed = client.post(
        f"/v1/sandboxes/{sandbox_id}/renew-expiration",
        json={"expiresAt": new_expiration.isoformat()},
    )

    assert renewed.status_code == 200
    assert datetime.fromisoformat(
        renewed.json()["expiresAt"].replace("Z", "+00:00")
    ) == new_expiration
    assert fake.last_update.expires_at_unix_seconds == int(new_expiration.timestamp())
    assert datetime.fromisoformat(cr["spec"]["expireTime"]) == new_expiration


def test_http_renew_reports_the_saved_whole_second_expiry(http_fsb):
    client, fake, _ = http_fsb
    sandbox_id = _create_fsb_sandbox(client)
    requested = datetime.now(timezone.utc).replace(microsecond=900_000) + timedelta(hours=2)

    renewed = client.post(
        f"/v1/sandboxes/{sandbox_id}/renew-expiration",
        json={"expiresAt": requested.isoformat()},
    )
    fetched = client.get(f"/v1/sandboxes/{sandbox_id}")

    assert renewed.status_code == 200
    saved = datetime.fromtimestamp(fake.last_update.expires_at_unix_seconds, tz=timezone.utc)
    assert saved == requested.replace(microsecond=0)
    for body in (renewed.json(), fetched.json()):
        assert datetime.fromisoformat(body["expiresAt"].replace("Z", "+00:00")) == saved


def test_http_renew_and_delete_use_uid_fences(http_fsb):
    client, fake, _ = http_fsb
    created = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
        },
    ).json()
    sandbox_id = created["id"]
    expires_at = datetime.now(timezone.utc) + timedelta(hours=2)

    renewed = client.post(
        f"/v1/sandboxes/{sandbox_id}/renew-expiration",
        json={"expiresAt": expires_at.isoformat()},
    )
    past = client.post(
        f"/v1/sandboxes/{sandbox_id}/renew-expiration",
        json={"expiresAt": (datetime.now(timezone.utc) - timedelta(seconds=1)).isoformat()},
    )
    deleted = client.delete(f"/v1/sandboxes/{sandbox_id}")

    assert renewed.status_code == 200
    assert fake.last_update.sandbox.expected_uid == f"uid-{sandbox_id}"
    assert fake.last_update.expected_generation == 1
    assert past.status_code == 400
    assert deleted.status_code == 204
    assert fake.last_delete.sandbox.expected_uid == f"uid-{sandbox_id}"


def test_http_renew_maps_fence_conflict_and_missing_sandbox(http_fsb):
    client, fake, _ = http_fsb
    created = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
        },
    ).json()
    expires_at = datetime.now(timezone.utc) + timedelta(hours=2)
    fake.abort_update_with = grpc.StatusCode.ABORTED

    conflict = client.post(
        f"/v1/sandboxes/{created['id']}/renew-expiration",
        json={"expiresAt": expires_at.isoformat()},
    )
    missing_renew = client.post(
        "/v1/sandboxes/fsb-missing/renew-expiration",
        json={"expiresAt": expires_at.isoformat()},
    )
    missing_delete = client.delete("/v1/sandboxes/fsb-missing")

    assert conflict.status_code == 409
    assert missing_renew.status_code == 404
    assert missing_delete.status_code == 404


def _create_fsb_sandbox(client) -> str:
    return client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
        },
    ).json()["id"]


def test_http_pause_and_resume_use_uid_fences_and_return_accepted(http_fsb):
    client, fake, _ = http_fsb
    sandbox_id = _create_fsb_sandbox(client)

    paused = client.post(f"/v1/sandboxes/{sandbox_id}/pause")
    resumed = client.post(f"/v1/sandboxes/{sandbox_id}/resume")

    assert paused.status_code == 202
    assert resumed.status_code == 202
    assert len(fake.pause_requests) == 1
    assert fake.pause_requests[0].sandbox.expected_uid == f"uid-{sandbox_id}"
    assert fake.pause_requests[0].sandbox.namespaced_name.name == sandbox_id
    assert fake.pause_requests[0].request_id != ""
    assert fake.resume_requests[0].sandbox.expected_uid == f"uid-{sandbox_id}"
    assert not fake.resume_requests[0].HasField("expires_at_unix_seconds")


def test_http_resume_null_timeout_preserves_fastpath_default(http_fsb):
    client, fake, _ = http_fsb
    sandbox_id = _create_fsb_sandbox(client)
    assert client.post(f"/v1/sandboxes/{sandbox_id}/pause").status_code == 202
    assert client.post(f"/v1/sandboxes/{sandbox_id}/resume", json={"timeout": None}).status_code == 202
    assert not fake.resume_requests[0].HasField("expires_at_unix_seconds")


@pytest.mark.parametrize("timeout", [1, 3600, 86400])
def test_http_resume_sets_fastpath_deadline(http_fsb, timeout):
    client, fake, _ = http_fsb
    sandbox_id = _create_fsb_sandbox(client)
    assert client.post(f"/v1/sandboxes/{sandbox_id}/pause").status_code == 202
    before = datetime.now(timezone.utc).timestamp()
    response = client.post(f"/v1/sandboxes/{sandbox_id}/resume", json={"timeout": timeout})
    after = datetime.now(timezone.utc).timestamp()
    assert response.status_code == 202
    assert len(fake.resume_requests) == 1
    assert before + timeout <= fake.resume_requests[0].expires_at_unix_seconds <= after + timeout + 1


def test_resume_expiration_uses_fastpath_v2_wire_field():
    # ResumeSandboxResponse from opensandbox-group/fast-sandbox at f5409701,
    # api/proto/v2/fastpath.proto. The ingress subset reserves SandboxInfo tag 11.
    response = pb2.ResumeSandboxResponse.FromString(bytes.fromhex("0a065880a8d6b907"))
    assert response.sandbox.expires_at_unix_seconds == 2_000_000_000


@pytest.mark.parametrize(
    ("timeout", "confirmed_expiration", "rpc_error", "expected_status", "expected_deadline", "warn"),
    [
        (3600, 2_000_000_000, None, 202, datetime(2033, 5, 18, 3, 33, 20, tzinfo=timezone.utc), False),
        (None, 2_000_000_000, None, 202, datetime(2033, 5, 18, 3, 33, 20, tzinfo=timezone.utc), False),
        (None, 253_402_300_799, None, 202, datetime(9999, 12, 31, 23, 59, 59, tzinfo=timezone.utc), False),
        (None, 253_402_300_800, None, 202, None, True),
        (3600, 253_402_300_800, None, 202, None, True),
        (3600, -1, None, 202, None, True),
        (3600, 0, None, 202, None, True),
        (None, 0, None, 202, None, False),
        (3600, 2_000_000_000, grpc.StatusCode.FAILED_PRECONDITION, 409, None, False),
    ],
    ids=[
        "explicit", "backend-default", "maximum", "overflow", "explicit-overflow",
        "negative", "unconfirmed", "unlimited", "rejected",
    ],
)
def test_http_resume_records_confirmed_expiration_in_lifecycle_history(
    http_fsb, monkeypatch, timeout, confirmed_expiration, rpc_error, expected_status, expected_deadline, warn
):
    from opensandbox_server.services import lifecycle_history as history

    client, fake, _ = http_fsb
    sandbox_id = _create_fsb_sandbox(client)
    assert client.post(f"/v1/sandboxes/{sandbox_id}/pause").status_code == 202
    fake.abort_resume_with = rpc_error
    fake.resume_expires_at_unix_seconds = confirmed_expiration
    repository = Mock(spec=["update_expiration"])
    monkeypatch.setattr(history, "lifecycle_history_enabled", lambda: True)
    monkeypatch.setattr(history, "get_lifecycle_history_repository", lambda: repository)

    payload = {"timeout": timeout} if timeout is not None else {}
    handler = _CapturingHandler()
    service_logger = logging.getLogger(_SERVICE_LOGGER)
    service_logger.addHandler(handler)
    try:
        response = client.post(f"/v1/sandboxes/{sandbox_id}/resume", json=payload)
    finally:
        service_logger.removeHandler(handler)
        history.drain_lifecycle_history_renewals()

    assert response.status_code == expected_status
    messages = [r.getMessage() for r in handler.records if "lifecycle history" in r.getMessage()]
    if warn:
        assert len(messages) == 1
        assert sandbox_id in messages[0]
        assert f"expires_at_unix_seconds={confirmed_expiration}" in messages[0]
    else:
        assert not messages
    if expected_deadline is not None:
        repository.update_expiration.assert_called_once_with(sandbox_id, expected_deadline)
    else:
        repository.update_expiration.assert_not_called()


def test_http_resume_rejects_unrepresentable_deadline_before_rpc(http_fsb):
    client, fake, _ = http_fsb
    sandbox_id = _create_fsb_sandbox(client)
    response = client.post(f"/v1/sandboxes/{sandbox_id}/resume", json={"timeout": 2**63 - 1})
    assert response.status_code == 400
    assert not fake.resume_requests


def test_http_pause_maps_precondition_to_conflict_and_missing_to_not_found(http_fsb):
    client, fake, _ = http_fsb
    sandbox_id = _create_fsb_sandbox(client)
    fake.abort_pause_with = grpc.StatusCode.FAILED_PRECONDITION

    conflict = client.post(f"/v1/sandboxes/{sandbox_id}/pause")
    missing = client.post("/v1/sandboxes/fsb-missing/pause")

    assert conflict.status_code == 409
    assert missing.status_code == 404


def test_http_resume_maps_precondition_to_conflict(http_fsb):
    client, fake, _ = http_fsb
    sandbox_id = _create_fsb_sandbox(client)
    fake.abort_resume_with = grpc.StatusCode.FAILED_PRECONDITION

    conflict = client.post(f"/v1/sandboxes/{sandbox_id}/resume")
    detail = conflict.json()["detail"]

    assert conflict.status_code == 409
    assert detail["code"] == "FSB::API_ERROR"


def test_http_pause_rejects_terminal_runtime_state(http_fsb):
    client, fake, _ = http_fsb
    sandbox_id = _create_fsb_sandbox(client)
    fake.crs[("ns-1", sandbox_id)]["status"]["runtime"]["state"] = "Failed"

    response = client.post(f"/v1/sandboxes/{sandbox_id}/pause")

    assert response.status_code == 409


def test_http_resume_rejects_paused_without_checkpoint(http_fsb):
    client, fake, _ = http_fsb
    sandbox_id = _create_fsb_sandbox(client)
    fake.crs[("ns-1", sandbox_id)]["status"]["runtime"] = {"state": "Paused"}

    response = client.post(f"/v1/sandboxes/{sandbox_id}/resume")

    assert response.status_code == 409


def test_get_reports_pause_lifecycle_states(http_fsb):
    client, fake, _ = http_fsb
    sandbox_id = _create_fsb_sandbox(client)
    cr_status = fake.crs[("ns-1", sandbox_id)]["status"]

    for cr_state, expected in (
        ("Pausing", "Pausing"),
        ("Publishing", "Paused"),
        ("Paused", "Paused"),
        ("Resuming", "Resuming"),
        ("Ready", "Running"),
    ):
        cr_status["runtime"]["state"] = cr_state
        cr_status["dataPlane"]["state"] = "Ready" if cr_state == "Ready" else "Unavailable"
        cr_status["conditions"] = [
            {
                "type": "Ready",
                "status": "True" if cr_state == "Ready" else "False",
                "observedGeneration": 1,
            }
        ]
        state = client.get(f"/v1/sandboxes/{sandbox_id}").json()["status"]["state"]
        assert state == expected, f"CR runtime {cr_state} must map to {expected}"


def test_diagnostics_use_new_structured_state(http_fsb):
    client, fake, service = http_fsb
    sandbox_id = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
        },
    ).json()["id"]
    content = service.get_sandbox_events(sandbox_id)

    assert '"runtime_state": "RUNTIME_STATE_READY"' in content
    assert '"data_plane_state": "DATA_PLANE_STATE_READY"' in content
    assert "sandbox ready" in content

    fake.diagnostic_runtime_state = 99
    assert '"runtime_state": "99"' in service.get_sandbox_events(sandbox_id)


def test_event_diagnostics_route_serves_events_without_sandbox_logs(http_fsb, monkeypatch):
    client, _, service = http_fsb
    sandbox_id = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
        },
    ).json()["id"]
    monkeypatch.setattr(diagnostics, "sandbox_service", service)
    app = FastAPI()
    app.include_router(diagnostics.router, prefix="/v1")

    with TestClient(app) as diagnostics_client:
        response = diagnostics_client.get(
            f"/v1/sandboxes/{sandbox_id}/diagnostics/events?scope=runtime"
        )

    assert response.status_code == 200, response.text
    body = response.json()
    assert body["kind"] == "events"
    assert body["scope"] == "runtime"
    assert "sandbox ready" in body["content"]


def test_event_diagnostics_enforce_stable_scope_contract(http_fsb):
    _, _, service = http_fsb

    with pytest.raises(HTTPException) as exc_info:
        service.get_sandbox_event_diagnostics("fsb-1", "lifecycle")

    assert exc_info.value.status_code == 400
    assert exc_info.value.detail == {
        "code": "DIAGNOSTICS_SCOPE_UNSUPPORTED",
        "message": (
            "Unsupported events diagnostics scope 'lifecycle'. Supported scopes: runtime, all."
        ),
    }


def test_unsupported_fsb_operations_are_explicit(http_fsb):
    _, _, service = http_fsb

    with pytest.raises(HTTPException) as exc_info:
        service.get_sandbox_logs("fsb-1")

    assert exc_info.value.status_code == 501


@pytest.mark.parametrize("pending", [False, True])
def test_http_create_handles_capacity_rejection_and_accepted_pending(http_fsb, pending):
    client, fake, _ = http_fsb
    fake.create_pending = pending
    if not pending:
        fake.reject_create_with = grpc.StatusCode.RESOURCE_EXHAUSTED
    response = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python"],
            "timeout": 60,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
        },
    )
    if pending:
        assert response.status_code == 202
        assert response.json()["status"]["state"] == "Pending"
    else:
        assert response.status_code == 429
        assert response.headers["Retry-After"] == "1"
        detail = response.json()["detail"]
        assert detail["message"] == "scripted rejection before persistence"
        assert detail["cause"] == "FastPath pool capacity is temporarily unavailable."


class _CapturingHandler(logging.Handler):
    """Collect records directly on the target logger.

    The app's dictConfig disables propagation, so pytest's caplog cannot
    see app records; attach our own (pattern from test_renew_intent_restart).
    """

    def __init__(self) -> None:
        super().__init__(level=logging.WARNING)
        self.records: list[logging.LogRecord] = []

    def emit(self, record: logging.LogRecord) -> None:
        self.records.append(record)


_SERVICE_LOGGER = "opensandbox_server.services.fast_sandbox.service"


def test_capacity_mapping_propagates_and_logs_underlying_fastpath_error(http_fsb):
    _, _, service = http_fsb
    exc = FastPathResourceExhausted(
        "RESOURCE_EXHAUSTED",
        "all Fastlet candidates rejected admission: load Firecracker snapshot: "
        "Error creating KVM object: No such device (os error 19)",
    )

    handler = _CapturingHandler()
    service_logger = logging.getLogger(_SERVICE_LOGGER)
    service_logger.addHandler(handler)
    try:
        error = service._fastpath_http_error(exc)
    finally:
        service_logger.removeHandler(handler)

    assert error.status_code == 429
    assert error.headers == {"Retry-After": "1"}
    assert error.detail["code"] == SandboxErrorCodes.FSB_API_ERROR
    assert error.detail["message"] == exc.message
    assert error.detail["cause"] == "FastPath pool capacity is temporarily unavailable."
    messages = [record.getMessage() for record in handler.records]
    assert messages, "expected a WARNING carrying the underlying FastPath message"
    assert "Error creating KVM object: No such device" in messages[0]


_HARD_AFFINITY_REJECTIONS = (
    (grpc.StatusCode.RESOURCE_EXHAUSTED, "required Fastlet fastlet-a has insufficient capacity", 429, "required Fastlet fastlet-a has insufficient capacity"),
    (grpc.StatusCode.UNAVAILABLE, "required Fastlet fastlet-a is not ready or is draining", 503, "required Fastlet fastlet-a is not ready or is draining"),
    (grpc.StatusCode.FAILED_PRECONDITION, "required Fastlet fastlet-a is no longer registered", 409, "required Fastlet fastlet-a is no longer registered"),
    (grpc.StatusCode.UNAVAILABLE, "failed to connect to all addresses; last error: UNKNOWN: ipv4:10.0.0.5:9090: Tls handshake failed", 503, "FastPath backend unavailable."),
)


def test_http_publishing_resume_and_create_hard_affinity_errors(http_fsb):
    client, fake, _ = http_fsb
    sandbox_id = _create_fsb_sandbox(client)
    cr_status = fake.crs[("ns-1", sandbox_id)]["status"]
    cr_status["runtime"] = {"state": "Publishing"}
    cr_status["dataPlane"]["state"] = "Unavailable"

    assert client.get(f"/v1/sandboxes/{sandbox_id}").json()["status"]["state"] == "Paused"
    assert client.post(f"/v1/sandboxes/{sandbox_id}/resume").status_code == 202

    create_payload = {
        "image": {"uri": "oci://registry.example.com/snap@sha256:" + "a" * 64},
        "entrypoint": ["python"],
        "timeout": 60,
        "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
    }
    for grpc_code, message, expected_http, expected_msg in _HARD_AFFINITY_REJECTIONS:
        fake.abort_resume_with, fake.abort_resume_message = grpc_code, message
        resp = client.post(f"/v1/sandboxes/{sandbox_id}/resume")
        assert resp.status_code == expected_http and resp.json()["detail"]["message"] == expected_msg

        fake.reject_create_with, fake.reject_create_message = grpc_code, message
        resp = client.post("/v1/sandboxes", json=create_payload)
        assert resp.status_code == expected_http and resp.json()["detail"]["message"] == expected_msg


def test_unavailable_mapping_logs_underlying_fastpath_error(http_fsb):
    _, _, service = http_fsb
    exc = FastPathUnavailable("UNAVAILABLE", "gRPC deadline exceeded after 30s")

    handler = _CapturingHandler()
    service_logger = logging.getLogger(_SERVICE_LOGGER)
    service_logger.addHandler(handler)
    try:
        error = service._fastpath_http_error(exc)
    finally:
        service_logger.removeHandler(handler)

    assert error.status_code == 503
    assert error.detail["message"] == "FastPath backend unavailable."
    assert "cause" not in error.detail
    assert handler.records and "gRPC deadline exceeded after 30s" in handler.records[0].getMessage()

    affinity = service._fastpath_http_error(
        FastPathUnavailable("UNAVAILABLE", "required Fastlet fastlet-a is not ready or is draining", expose_message=True)
    )
    assert affinity.status_code == 503
    assert affinity.detail["message"] == "required Fastlet fastlet-a is not ready or is draining"
    assert affinity.detail["cause"] == "FastPath backend unavailable."


def _gateway_config(mode="header"):
    return IngressConfig.model_validate(
        {
            "mode": "gateway",
            "gateway": {
                "address": "*.example.com" if mode == "wildcard" else "ingress.example.com",
                "route": {"mode": mode},
            },
            "secure_access": {
                "active_key": "k",
                "keys": [{"key_id": "k", "key": "c2hhcmVkLXNlY3JldA=="}],
            },
        }
    )


@pytest.mark.asyncio
@pytest.mark.parametrize("composite", [False, True], ids=["direct", "composite"])
async def test_fsb_endpoint_does_not_wait_for_a_worker(http_fsb, monkeypatch, composite):
    client, fake, fsb = http_fsb
    fsb._app_config.ingress = _gateway_config("header")
    fake.crs[("ns-1", "fsb-123")] = {
        "metadata": {"namespace": "ns-1", "name": "fsb-123", "uid": "uid-fsb-123"},
        "spec": {},
    }
    if composite:
        service = CompositeSandboxService(Mock(spec=KubernetesSandboxService), fsb)
        monkeypatch.setattr(lifecycle, "sandbox_service", service)

    # The execd port needs the Sandbox CR. In steady state it is in the informer's cache.
    informer = fsb._kubernetes_client()._get_informer(
        "sandbox.fast.io", "v1alpha2", "sandboxes", "ns-1"
    )
    assert informer._full_resync()

    # Reserve the only token. Neither the lookup nor FastAPI response validation
    # should need a worker. The timeout only bounds a regression.
    limiter = anyio.to_thread.current_default_thread_limiter()
    original = limiter.total_tokens
    limiter.total_tokens = 1
    try:
        async with limiter, httpx.AsyncClient(
            transport=httpx.ASGITransport(app=client.app), base_url="http://test"
        ) as session:
            response = await asyncio.wait_for(
                session.get("/v1/sandboxes/fsb-123/endpoints/44772"), timeout=2
            )
    finally:
        limiter.total_tokens = original

    assert response.status_code == 200
    assert response.headers["OPEN-SANDBOX-ORIGIN"] == "template"
    assert response.json() == fsb.get_endpoint("fsb-123", 44772).model_dump()


@pytest.mark.asyncio
@pytest.mark.parametrize("composite", [False, True], ids=["direct", "composite"])
async def test_fsb_execd_endpoint_reads_the_api_server_off_the_event_loop(
    http_fsb, monkeypatch, composite
):
    """Without a cached Sandbox CR, a slow API server must not hold up other requests."""
    client, fake, fsb = http_fsb
    fsb._app_config.ingress = _gateway_config("header")
    if composite:
        service = CompositeSandboxService(Mock(spec=KubernetesSandboxService), fsb)
        monkeypatch.setattr(lifecycle, "sandbox_service", service)
    fake.crs[("tenant-a", "fsb-123")] = {
        "metadata": {"namespace": "tenant-a", "name": "fsb-123"}, "spec": {},
    }
    api = _annotation_api(fsb)
    get_cr = api.get_namespaced_custom_object.side_effect
    readers = []

    def read(**kwargs):
        readers.append(threading.get_ident())
        return get_cr(**kwargs)

    api.get_namespaced_custom_object.side_effect = read
    previous = get_current_tenant()
    set_current_tenant(TenantEntry(name="tenant-a", namespace="tenant-a"))
    try:
        async with httpx.AsyncClient(
            transport=httpx.ASGITransport(app=client.app), base_url="http://test"
        ) as session:
            found = await session.get("/v1/sandboxes/fsb-123/endpoints/44772")
            missing = await session.get("/v1/sandboxes/fsb-456/endpoints/44772")
            user_port = await session.get("/v1/sandboxes/fsb-123/endpoints/8080")
            missing_user_port = await session.get("/v1/sandboxes/fsb-456/endpoints/8080")
            assert len(readers) == 4
            assert threading.get_ident() not in readers
        assert found.json() == fsb.get_endpoint("fsb-123", 44772).model_dump()
        assert user_port.json() == fsb.get_endpoint("fsb-123", 8080).model_dump()
    finally:
        set_current_tenant(previous)

    assert [r.status_code for r in (found, missing, user_port, missing_user_port)] == [
        200,
        404,
        200,
        404,
    ]


@pytest.mark.asyncio
@pytest.mark.parametrize("composite", [False, True], ids=["standalone", "composite"])
async def test_blocking_endpoint_lookup_stays_off_event_loop(http_fsb, monkeypatch, composite):
    client, _, fsb = http_fsb
    loop_thread = threading.get_ident()
    calls = []

    def lookup(sandbox_id, port, resolve_internal=False, expires=None, use_proxy_host=False):
        calls.append((threading.get_ident(), sandbox_id, port, expires, get_current_tenant()))
        return Endpoint(endpoint="example.test:8080")

    backend = Mock(spec=KubernetesSandboxService)
    backend.get_endpoint.side_effect = lookup
    service = CompositeSandboxService(backend, fsb) if composite else backend
    # A prefix alone cannot opt a standalone synchronous service into inline execution.
    sandbox_id = "sbx-123" if composite else "fsb-123"
    monkeypatch.setattr(lifecycle, "sandbox_service", service)
    tenant = TenantEntry(name="tenant-a", namespace="tenant-a")
    previous = get_current_tenant()
    set_current_tenant(tenant)
    try:
        async with httpx.AsyncClient(
            transport=httpx.ASGITransport(app=client.app), base_url="http://test"
        ) as session:
            response = await session.get(f"/v1/sandboxes/{sandbox_id}/endpoints/8080?expires=123")
    finally:
        set_current_tenant(previous)

    assert response.status_code == 200
    assert response.json() == {"endpoint": "example.test:8080"}
    [(worker, sid, port, expires, current)] = calls
    assert worker != loop_thread
    assert (sid, port, expires, current) == (sandbox_id, 8080, 123, tenant)


@pytest.mark.parametrize("mode", ["header", "uri"])
def test_http_endpoint_matches_go_scope_without_fastpath_lookup(http_fsb, monkeypatch, mode):
    client, fake, service = http_fsb
    fake.crs[("tenant-a", "sandbox-123")] = {
        "metadata": {"namespace": "tenant-a", "name": "sandbox-123"}, "spec": {},
    }
    service._app_config.ingress = _gateway_config(mode)
    fastpath = Mock(spec=FastPathClient)
    monkeypatch.setattr(service, "_fastpath", fastpath)
    previous = get_current_tenant()
    set_current_tenant(TenantEntry(name="tenant-a", namespace="tenant-a"))
    try:
        response = client.get(
            "/v1/sandboxes/sandbox-123/endpoints/44772",
            headers={"X-Namespace": "attacker"},
        )
    finally:
        set_current_tenant(previous)
    assert response.status_code == 200
    scope = "f1.dGVuYW50LWE.c2FuZGJveC0xMjM.44772.k.gtJzW337dCO-kStxh2GPfA"
    body = response.json()
    if mode == "header":
        assert body == {
            "endpoint": "ingress.example.com",
            "headers": {"OpenSandbox-Ingress-To": scope},
        }
    else:
        assert body["endpoint"] == f"ingress.example.com/{scope}"
        assert not body.get("headers")
    assert fastpath.mock_calls == []


@pytest.fixture
def template_artifact(http_fsb):
    _, _, service = http_fsb
    service._template_service = Mock()
    service._template_service.resolve_template_artifact.return_value = (
        "tpl-test", ["sleep", "86400"], {"cpu": "1", "memory": "512Mi"},
    )
    return {
        "templateId": "tpl-test",
        "timeout": 3600,
        "extensions": {"bootstrap.execd.runtime-init": "enable"},
    }


@pytest.mark.parametrize("env", [None, {}], ids=["omitted-env", "empty-env"])
def test_template_identity_only_runtime_init_binding(http_fsb, template_artifact, env):
    client, fake, service = http_fsb
    assert service._execd_token_manager is None
    service._app_config.ingress = _gateway_config()
    fake.pools[_DEFAULT_POOL] = _pool_cr(handlers=("egress", "runtime-init"))
    body = template_artifact
    if env is not None:
        body["env"] = env
    sandbox_ids = {body["templateId"]}
    for _ in range(2):
        response = client.post("/v1/sandboxes", json=body)
        assert response.status_code == 202, response.text
        sandbox_id = response.json()["id"]
        assert sandbox_id not in sandbox_ids
        sandbox_ids.add(sandbox_id)
        create = fake.last_create
        assert create.request_id == sandbox_id
        assert not create.envs
        assert [b.handler for b in create.action_bindings] == ["egress", "runtime-init"]
        assert json.loads(create.action_bindings[1].input) == {
            "sandboxId": sandbox_id, "generation": 1,
            "entrypointPolicy": "keep", "preserveRuntimeState": False, "envs": {},
        }
        endpoint = client.get(f"/v1/sandboxes/{sandbox_id}/endpoints/44772")
        assert endpoint.status_code == 200
        assert OPEN_SANDBOX_EXECD_ACCESS_TOKEN_HEADER not in endpoint.json()["headers"]


@pytest.fixture
def token_template(http_fsb, tmp_path, template_artifact):
    client, fake, service = http_fsb
    key_file = tmp_path / "execd-keys.json"
    key_file.write_text(json.dumps({
        "active": "v1", "keys": {"v1": base64.b64encode(b"a" * 32).decode()},
    }))
    service._app_config.execd = ExecdConfig(auth_signing_key_file=str(key_file))
    service._execd_token_manager = ExecdTokenManager(service._app_config.execd)
    service._app_config.ingress = _gateway_config()
    fake.pools[_DEFAULT_POOL] = _pool_cr(handlers=("egress", "runtime-init"))
    response = client.post("/v1/sandboxes", json=template_artifact)
    assert response.status_code == 202
    return client, fake, service, response.json()["id"]


@pytest.mark.parametrize("mode", ["header", "uri", "wildcard"])
def test_template_endpoint_returns_execd_token_without_losing_route(token_template, mode):
    client, fake, service, sandbox_id = token_template
    service._app_config.ingress = _gateway_config(mode)
    response = client.get(f"/v1/sandboxes/{sandbox_id}/endpoints/44772")
    assert response.status_code == 200
    body = response.json()
    token = body["headers"][OPEN_SANDBOX_EXECD_ACCESS_TOKEN_HEADER]
    init_input = fake.crs[("ns-1", sandbox_id)]["spec"]["actionBindings"][1]["input"]
    payload = json.loads(init_input)
    assert "sha256:" + hashlib.sha256(token.encode()).hexdigest() == payload["accessTokenHash"]
    assert token not in init_input
    if mode == "header":
        assert body["headers"]["OpenSandbox-Ingress-To"].startswith("f1.")
    else:
        assert body["headers"] == {OPEN_SANDBOX_EXECD_ACCESS_TOKEN_HEADER: token}
        assert sandbox_id in body["endpoint"] if mode == "wildcard" else "/f1." in body["endpoint"]
    for port in (8080, 18080):
        other = client.get(f"/v1/sandboxes/{sandbox_id}/endpoints/{port}")
        assert other.status_code == 200
        assert OPEN_SANDBOX_EXECD_ACCESS_TOKEN_HEADER not in (other.json().get("headers") or {})


def test_template_resume_and_server_restart_preserve_token(token_template):
    client, fake, service, sandbox_id = token_template
    before = service.get_endpoint(sandbox_id, 44772)
    bindings = deepcopy(fake.crs[("ns-1", sandbox_id)]["spec"]["actionBindings"])
    with patch.object(service._execd_token_manager, "mint_env_value", side_effect=AssertionError("must not mint on resume")):
        assert client.post(f"/v1/sandboxes/{sandbox_id}/pause").status_code == 202
        assert client.post(f"/v1/sandboxes/{sandbox_id}/resume").status_code == 202
        assert service.get_endpoint(sandbox_id, 44772) == before
    assert fake.crs[("ns-1", sandbox_id)]["spec"]["actionBindings"] == bindings
    assert len(fake.resume_requests) == 1
    assert fake.resume_requests[0].sandbox.expected_uid == f"uid-{sandbox_id}"
    with open(service._app_config.execd.auth_signing_key_file, "w") as key_file:
        json.dump({
            "active": "v2",
            "keys": {
                "v1": base64.b64encode(b"a" * 32).decode(),
                "v2": base64.b64encode(b"b" * 32).decode(),
            },
        }, key_file)
    restarted = FastSandboxService(service._app_config, fastpath_client=service._fastpath, k8s_client=service._k8s_client)
    try:
        assert restarted.get_endpoint(sandbox_id, 44772) == before
    finally:
        restarted.close()


@pytest.mark.parametrize("failure", [
    "missing-config", "unknown-key", "bad-json", "not-object", "missing-verifier",
    "missing-hash", "plaintext", "hash-mismatch", "bad-verifier", "non-ascii-verifier",
])
def test_template_endpoint_credentials_fail_closed(token_template, failure):
    client, fake, service, sandbox_id = token_template
    binding = fake.crs[("ns-1", sandbox_id)]["spec"]["actionBindings"][1]
    payload = json.loads(binding["input"])
    if failure == "missing-config":
        service._execd_token_manager = None
    elif failure == "unknown-key":
        payload["accessTokenVerifier"] = payload["accessTokenVerifier"].replace("sha256:v1:", "sha256:removed:")
    elif failure == "missing-verifier":
        del payload["accessTokenVerifier"]
    elif failure == "missing-hash":
        del payload["accessTokenHash"]
    elif failure == "plaintext":
        payload["accessTokenVerifier"] = "must-not-be-returned"
    elif failure == "hash-mismatch":
        payload["accessTokenHash"] = "sha256:" + "0" * 64
    elif failure == "bad-verifier":
        payload["accessTokenHash"] = "sha256:" + "0" * 64
        payload["accessTokenVerifier"] = "sha256:v1:nonce:" + "0" * 64
    elif failure == "non-ascii-verifier":
        payload["accessTokenHash"] = "sha256:坏"
        payload["accessTokenVerifier"] = "sha256:v1:nonce:坏"
    binding["input"] = "{" if failure == "bad-json" else "[]" if failure == "not-object" else json.dumps(payload)
    response = client.get(f"/v1/sandboxes/{sandbox_id}/endpoints/44772")
    assert response.status_code == 503
    assert response.json()["detail"]["code"] == "FSB::API_ERROR"
    assert "sha256:" not in response.text
    assert "must-not-be-returned" not in response.text


def test_template_endpoint_legacy_binding_has_no_token(token_template):
    client, fake, _, sandbox_id = token_template
    binding = fake.crs[("ns-1", sandbox_id)]["spec"]["actionBindings"][1]
    payload = json.loads(binding["input"])
    del payload["accessTokenHash"]
    del payload["accessTokenVerifier"]
    binding["input"] = json.dumps(payload)
    response = client.get(f"/v1/sandboxes/{sandbox_id}/endpoints/44772")
    assert response.status_code == 200
    assert OPEN_SANDBOX_EXECD_ACCESS_TOKEN_HEADER not in response.json()["headers"]


def test_template_endpoint_does_not_read_another_tenants_token(token_template):
    client, _, _, sandbox_id = token_template
    previous = get_current_tenant()
    set_current_tenant(TenantEntry(name="tenant-a", namespace="tenant-a"))
    try:
        response = client.get(f"/v1/sandboxes/{sandbox_id}/endpoints/44772", headers={"X-Namespace": "ns-1"})
    finally:
        set_current_tenant(previous)
    assert response.status_code == 404


def test_template_endpoint_rejects_server_proxy(token_template, monkeypatch):
    client, _, service, sandbox_id = token_template
    monkeypatch.setattr(lifecycle, "get_config", lambda: service._app_config)
    response = client.get(f"/v1/sandboxes/{sandbox_id}/endpoints/44772?use_server_proxy=true")
    assert response.status_code == 400
    assert "use_server_proxy is not supported" in response.json()["detail"]["message"]


@pytest.mark.parametrize("port", [8080, 18080])
def test_endpoint_binds_port_and_default_namespace(http_fsb, port):
    client, fake, service = http_fsb
    service._app_config.ingress = _gateway_config()
    fake.crs[("ns-1", "fsb-123")] = {
        "metadata": {"namespace": "ns-1", "name": "fsb-123", "uid": "uid-fsb-123"},
        "spec": {},
    }
    response = client.get(f"/v1/sandboxes/fsb-123/endpoints/{port}")
    assert response.status_code == 200
    scope = response.json()["headers"]["OpenSandbox-Ingress-To"]
    assert scope.startswith(f"f1.bnMtMQ.ZnNiLTEyMw.{port}.k.")


@pytest.mark.parametrize(
    "invalid", ["no_gateway", "no_keys", "expired", "negative_expires", "port", "identity"]
)
def test_endpoint_rejects_unsupported_or_invalid_routes(http_fsb, invalid):
    _, fake, service = http_fsb
    config = service._app_config
    config.ingress = _gateway_config()
    fake.crs[("ns-1", "fsb-123")] = {
        "metadata": {"namespace": "ns-1", "name": "fsb-123", "uid": "uid-fsb-123"},
        "spec": {},
    }
    if invalid == "no_gateway":
        config.ingress = None
    elif invalid == "no_keys":
        config.ingress.secure_access = None
    expires_arg = None
    if invalid == "expired":
        expires_arg = 1
    elif invalid == "negative_expires":
        expires_arg = -5
    with pytest.raises(HTTPException) as exc_info:
        service.get_endpoint(
            "bad\nidentity" if invalid == "identity" else "fsb-123",
            0 if invalid == "port" else 44772,
            expires=expires_arg,
        )
    assert exc_info.value.status_code == 400


@pytest.mark.parametrize("with_keys", [False, True])
@pytest.mark.parametrize("port", [1, 8080, 44772, 65535])
def test_http_wildcard_endpoint_without_routing_headers(http_fsb, monkeypatch, with_keys, port):
    client, fake, service = http_fsb
    service._app_config.ingress = _gateway_config("wildcard")
    if not with_keys:
        service._app_config.ingress.secure_access = None
    fastpath = Mock(spec=FastPathClient)
    monkeypatch.setattr(service, "_fastpath", fastpath)
    sandbox_id = service.generate_sandbox_id()
    fake.crs[("ns-1", sandbox_id)] = {
        "metadata": {"namespace": "ns-1", "name": sandbox_id}, "spec": {},
    }

    response = client.get(f"/v1/sandboxes/{sandbox_id}/endpoints/{port}")

    assert response.status_code == 200
    assert response.json() == {"endpoint": f"{sandbox_id}-{port}.example.com"}
    assert fastpath.mock_calls == []


@pytest.mark.parametrize("sandbox_id", ["fsb-a.b", "fsb-A", "fsb-a_b", "fsb-a-", "sandbox-123", "fsb-" + "a" * 54])
def test_wildcard_endpoint_rejects_invalid_dns_labels(http_fsb, sandbox_id):
    _, _, service = http_fsb
    service._app_config.ingress = _gateway_config("wildcard")
    with pytest.raises(HTTPException) as exc_info:
        service.get_endpoint(sandbox_id, 44772)
    assert exc_info.value.status_code == 400


def test_wildcard_endpoint_accepts_maximum_dns_label(http_fsb):
    _, fake, service = http_fsb
    service._app_config.ingress = _gateway_config("wildcard")
    sandbox_id = "fsb-" + "a" * 53
    fake.crs[("ns-1", sandbox_id)] = {
        "metadata": {"namespace": "ns-1", "name": sandbox_id}, "spec": {},
    }
    endpoint = service.get_endpoint(sandbox_id, 44772)
    assert endpoint.endpoint == f"{sandbox_id}-44772.example.com"
    assert len(endpoint.endpoint.split(".")[0]) == 63
    assert not endpoint.headers


def test_wildcard_endpoint_supports_signed_expires_and_enforces_dns_limit(http_fsb):
    import time

    _, fake, service = http_fsb
    service._app_config.ingress = _gateway_config("wildcard")
    sandbox_id = service.generate_sandbox_id()
    fake.crs[("ns-1", sandbox_id)] = {
        "metadata": {
            "namespace": "ns-1",
            "name": sandbox_id,
            "uid": f"uid-{sandbox_id}",
            "annotations": {"opensandbox.io/secure-access": "v1:k"},
        },
        "spec": {},
    }
    expires = int(time.time()) + 3600
    endpoint = service.get_endpoint(sandbox_id, 44772, expires=expires)
    label = endpoint.endpoint.split(".")[0]
    assert len(label) <= 63
    assert label.startswith(f"{sandbox_id}-44772-")
    assert not endpoint.headers

    # Missing secure_access keys rejects signed wildcard routes.
    service._app_config.ingress.secure_access = None
    with pytest.raises(HTTPException) as exc_info:
        service.get_endpoint(sandbox_id, 44772, expires=expires)
    assert exc_info.value.status_code == 400


@pytest.mark.parametrize("route_mode", ["header", "uri", "wildcard"])
def test_fsb_secure_access_create_and_endpoint_lifecycle(http_fsb, route_mode):
    import time
    from opensandbox_server.services.constants import OPEN_SANDBOX_SECURE_ACCESS_HEADER
    from opensandbox_server.services.fast_sandbox.endpoint import derive_static_secure_access_token

    client, fake, service = http_fsb
    service._app_config.ingress = _gateway_config(route_mode)

    create_resp = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["sleep", "600"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
            "secureAccess": True,
        },
    )
    assert create_resp.status_code == 202, create_resp.text
    sandbox_id = create_resp.json()["id"]
    assert fake.last_create.annotations["opensandbox.io/secure-access"] == "v1:k"

    expected_static = derive_static_secure_access_token(
        service._app_config.ingress.secure_access, "k", "ns-1", sandbox_id, f"uid-{sandbox_id}"
    )

    ep_resp = client.get(f"/v1/sandboxes/{sandbox_id}/endpoints/8080")
    assert ep_resp.status_code == 200, ep_resp.text
    ep_body = ep_resp.json()
    assert ep_body["headers"][OPEN_SANDBOX_SECURE_ACCESS_HEADER] == expected_static
    if route_mode == "header":
        assert ep_body["headers"]["OpenSandbox-Ingress-To"].startswith("f1.")
    elif route_mode == "uri":
        assert "/f1." in ep_body["endpoint"]

    expires = int(time.time()) + 3600
    signed_resp = client.get(f"/v1/sandboxes/{sandbox_id}/endpoints/8080?expires={expires}")
    assert signed_resp.status_code == 200, signed_resp.text
    signed_body = signed_resp.json()
    assert OPEN_SANDBOX_SECURE_ACCESS_HEADER not in (signed_body.get("headers") or {})
    if route_mode == "header":
        assert signed_body["headers"]["OpenSandbox-Ingress-To"].startswith("f2.")
    elif route_mode == "uri":
        assert "/f2." in signed_body["endpoint"]
    else:
        assert signed_body["endpoint"].startswith(f"{sandbox_id}-8080-")


def test_fsb_secure_access_rolls_back_when_fastpath_drops_annotations(http_fsb):
    client, fake, service = http_fsb
    service._app_config.ingress = _gateway_config("header")
    fake.drop_annotations = True
    informer = service._kubernetes_client()._get_informer(
        "sandbox.fast.io", "v1alpha2", "sandboxes", "ns-1"
    )
    assert informer._full_resync()

    resp = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["sleep", "600"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
            "secureAccess": True,
        },
    )
    assert resp.status_code == 503
    assert fake.last_delete is not None
    assert fake.crs == {}
    sandbox_id = fake.last_create.request_id
    uid = f"uid-{sandbox_id}"
    assert fake.last_delete.sandbox.expected_uid == uid
    assert informer.list_if_synced() is None
    informer._handle_event({
        "type": "DELETED",
        "object": {"metadata": {"name": sandbox_id, "uid": uid, "resourceVersion": "gone"}},
    })
    assert informer.list_if_synced() == []
    assert informer._pending_writes == {}


def test_fsb_secure_access_requires_gateway_and_keys(http_fsb):
    client, _, service = http_fsb
    service._app_config.ingress = None
    resp = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["sleep", "600"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
            "secureAccess": True,
        },
    )
    assert resp.status_code == 400


def test_fsb_secure_access_image_injects_execd_token_when_signing_configured(
    http_fsb, snapshot_token_manager
):
    from opensandbox_server.services.constants import OPEN_SANDBOX_SECURE_ACCESS_HEADER

    client, fake, service = http_fsb
    service._app_config.ingress = _gateway_config("header")

    resp = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["sleep", "600"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
            "secureAccess": True,
        },
    )
    assert resp.status_code == 202, resp.text
    sandbox_id = resp.json()["id"]
    verifier = fake.last_create.envs["EXECD_ACCESS_TOKEN"]
    assert verifier.startswith("sha256:")

    ep = client.get(f"/v1/sandboxes/{sandbox_id}/endpoints/44772")
    assert ep.status_code == 200, ep.text
    headers = ep.json()["headers"]
    assert headers[OPEN_SANDBOX_SECURE_ACCESS_HEADER]
    assert headers[OPEN_SANDBOX_EXECD_ACCESS_TOKEN_HEADER] == snapshot_token_manager.resolve_raw_token(verifier)


def test_fsb_secure_access_template_create_allowed_without_runtime_init(http_fsb, template_artifact):
    from opensandbox_server.services.constants import OPEN_SANDBOX_SECURE_ACCESS_HEADER

    client, fake, service = http_fsb
    service._app_config.ingress = _gateway_config("header")
    fake.pools[_DEFAULT_POOL] = _pool_cr(handlers=("egress",))

    resp = client.post(
        "/v1/sandboxes",
        json={
            "templateId": template_artifact["templateId"],
            "timeout": 3600,
            "secureAccess": True,
        },
    )
    assert resp.status_code == 202, resp.text
    sandbox_id = resp.json()["id"]
    assert fake.last_create.annotations["opensandbox.io/secure-access"] == "v1:k"

    ep = client.get(f"/v1/sandboxes/{sandbox_id}/endpoints/8080")
    assert ep.status_code == 200, ep.text
    assert ep.json()["headers"][OPEN_SANDBOX_SECURE_ACCESS_HEADER]


def test_fsb_secure_access_missing_key_id_or_malformed_annotation_fails_closed_503(http_fsb):
    client, fake, service = http_fsb
    service._app_config.ingress = _gateway_config("header")
    fake.crs[("ns-1", "fsb-retired")] = {
        "metadata": {
            "namespace": "ns-1",
            "name": "fsb-retired",
            "uid": "uid-retired",
            "annotations": {"opensandbox.io/secure-access": "v1:z"},
        },
        "spec": {},
    }
    resp = client.get("/v1/sandboxes/fsb-retired/endpoints/8080")
    assert resp.status_code == 503

    fake.crs[("ns-1", "fsb-bad-ann")] = {
        "metadata": {
            "namespace": "ns-1",
            "name": "fsb-bad-ann",
            "uid": "uid-bad",
            "annotations": {"opensandbox.io/secure-access": "corrupted"},
        },
        "spec": {},
    }
    resp = client.get("/v1/sandboxes/fsb-bad-ann/endpoints/8080")
    assert resp.status_code == 503


def test_fsb_secure_access_cross_language_vectors():
    from opensandbox_server.services.fast_sandbox.endpoint import (
        build_endpoint,
        derive_static_secure_access_token,
    )

    ingress = _gateway_config("header")
    ep = build_endpoint(ingress, "tenant-a", "fsb-123", 8080, expires=2_000_000_000, now_unix=1_900_000_000)
    assert ep.headers["OpenSandbox-Ingress-To"] == "f2.dGVuYW50LWE.ZnNiLTEyMw.8080.x2qxvk.k.vDooo0Snt9WTqZ9IP2jzmQ"
    static_tok = derive_static_secure_access_token(
        ingress.secure_access, "k", "tenant-a", "fsb-123", "uid-fsb-123"
    )
    assert static_tok == "JN9oY5RMZ2rCn5Gh_K7ol-29JG1-crKS"


def test_fsb_snapshot_operations_rejected(http_fsb):
    """Snapshot operations on fsb (fsb-) sandboxes are explicitly rejected
    at the service layer even though the kubernetes snapshot runtime is
    available for container-sandbox workloads."""
    client, fake, service = http_fsb
    sandbox_id = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
        },
    ).json()["id"]

    response = client.post(f"/v1/sandboxes/{sandbox_id}/snapshots")
    assert response.status_code in (400, 404, 501)


def test_background_renew_resolves_tenant_namespace(http_fsb):
    client, fake, service = http_fsb
    sandbox_id = client.post(
        "/v1/sandboxes",
        json={
            "image": {"uri": "python:3.11"},
            "entrypoint": ["python"],
            "timeout": 3600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
        },
    ).json()["id"]
    sandbox = fake.sandboxes.pop(("ns-1", sandbox_id))
    fake.sandboxes[("tenant-a", sandbox_id)] = sandbox
    cr = fake.crs.pop(("ns-1", sandbox_id))
    cr["metadata"]["namespace"] = "tenant-a"
    fake.crs[("tenant-a", sandbox_id)] = cr
    service.set_tenant_provider(
        SimpleNamespace(list_tenants=lambda: [SimpleNamespace(namespace="tenant-a")])
    )

    service.renew_expiration(
        sandbox_id,
        request=RenewSandboxExpirationRequest(
            expiresAt=datetime.now(timezone.utc) + timedelta(hours=2)
        ),
    )

    assert fake.last_get.sandbox.namespaced_name.namespace == "tenant-a"
    assert fake.last_update.sandbox.namespaced_name.namespace == "tenant-a"


def test_background_lookup_does_not_treat_fastpath_failure_as_namespace_miss(http_fsb):
    _, fake, service = http_fsb
    fake.get_error_by_namespace["ns-1"] = grpc.StatusCode.UNAVAILABLE
    service.set_tenant_provider(
        SimpleNamespace(list_tenants=lambda: [SimpleNamespace(namespace="tenant-a")])
    )

    with pytest.raises(HTTPException) as exc_info:
        service.renew_expiration(
            "fsb-1",
            request=RenewSandboxExpirationRequest(
                expiresAt=datetime.now(timezone.utc) + timedelta(hours=2)
            ),
        )

    assert exc_info.value.status_code == 503


def test_http_create_returns_503_when_fastpath_is_unavailable(monkeypatch):
    config = AppConfig(
        server=ServerConfig(host="0.0.0.0", port=8080, api_key="x"),
        runtime=RuntimeConfig(type="kubernetes", execd_image="ghcr.io/opensandbox/execd:latest"),
        kubernetes=KubernetesRuntimeConfig(
            namespace="ns-1",
            fastpath_endpoint="127.0.0.1:1",
            fastpath_timeout_seconds=1,
        ),
    )
    fastpath = FastPathClient(endpoint="127.0.0.1:1", timeout_seconds=1)
    # The pool resolves from Kubernetes; only FastPath is unreachable.
    with patch.object(K8sClient, "_load_config"):
        k8s = K8sClient(KubernetesRuntimeConfig())
    api = Mock(spec=CustomObjectsApi)
    api.get_namespaced_custom_object.return_value = _pool_cr()
    k8s._custom_objects_api = api
    monkeypatch.setattr(WorkloadInformer, "start", lambda self: None)
    service = FastSandboxService(config, fastpath_client=fastpath, k8s_client=k8s)
    monkeypatch.setattr(lifecycle, "sandbox_service", service)
    app = FastAPI()
    app.include_router(lifecycle.router, prefix="/v1")

    try:
        with TestClient(app) as client:
            response = client.post(
                "/v1/sandboxes",
                json={
                    "image": {"uri": "python:3.11"},
                    "entrypoint": ["python"],
                    "timeout": 3600,
                    "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
                },
            )
            assert response.status_code == 503
    finally:
        service.close()


@pytest.mark.parametrize("sandbox_id,is_fsb", [("fsb-123", True), ("flt-123", False)])
def test_composite_routes_only_fsb_prefix(sandbox_id, is_fsb):
    kubernetes = Mock(spec=KubernetesSandboxService)
    fsb = Mock(spec=FastSandboxService)
    service = CompositeSandboxService(kubernetes, fsb)
    expected, other = (fsb, kubernetes) if is_fsb else (kubernetes, fsb)

    assert service.get_sandbox(sandbox_id) is expected.get_sandbox.return_value
    expected.get_sandbox.assert_called_once_with(sandbox_id)
    other.get_sandbox.assert_not_called()

    service.resume_sandbox_with_timeout(sandbox_id, 120)
    expected.resume_sandbox_with_timeout.assert_called_once_with(sandbox_id, 120)
    other.resume_sandbox_with_timeout.assert_not_called()


def test_fsb_list_excludes_old_prefix(persisted_fsb):
    client, fake, _, sandbox_id = persisted_fsb
    old = deepcopy(fake.crs[("ns-1", sandbox_id)])
    old["metadata"]["name"] = "flt-123"
    fake.crs[("ns-1", "flt-123")] = old

    response = client.get("/v1/sandboxes")
    assert response.status_code == 200
    assert [item["id"] for item in response.json()["items"]] == [sandbox_id]


def test_pool_is_resource_aware_requires_explicit_resource_aware_profile():
    """The gate fails safe: only an explicit RESOURCE_AWARE mode passes."""
    assert not FastSandboxService._pool_is_resource_aware(
        pb2.PoolInfo(namespace="ns-1", name="p")
    )
    assert not FastSandboxService._pool_is_resource_aware(
        pb2.PoolInfo(
            namespace="ns-1",
            name="p",
            sandbox_resource_profile=pb2.SandboxResourceProfileInfo(),
        )
    )
    assert not FastSandboxService._pool_is_resource_aware(
        pb2.PoolInfo(
            namespace="ns-1",
            name="p",
            sandbox_resource_profile=pb2.SandboxResourceProfileInfo(
                mode=pb2.SANDBOX_RESOURCE_MODE_LEGACY_SLOT
            ),
        )
    )
    assert FastSandboxService._pool_is_resource_aware(
        pb2.PoolInfo(
            namespace="ns-1",
            name="p",
            sandbox_resource_profile=pb2.SandboxResourceProfileInfo(
                mode=pb2.SANDBOX_RESOURCE_MODE_RESOURCE_AWARE
            ),
        )
    )

@pytest.fixture
def fsb_restore(http_fsb, monkeypatch, tmp_path):
    _, _, service = http_fsb
    repo = SQLiteSnapshotRepository(tmp_path / "restore.db")
    monkeypatch.setattr(
        "opensandbox_server.services.snapshot_restore.get_snapshot_repository", lambda: repo
    )
    snapshots = PersistedSnapshotService(repo, service, recover_unfinished_snapshots=False)
    monkeypatch.setattr(lifecycle, "snapshot_service", snapshots)

    def publish(
        *, mode="full", image="native-source", runtime_envs=None, auth=False,
        namespace="ns-1", runtime_init=True,
    ):
        record = SnapshotRecord(
            id="snap-runtime-init",
            source_sandbox_id="deleted-source",
            namespace=namespace,
            mode=mode,
            restore_config=SnapshotRestoreConfig(
                backend="fsb", image=image,
                limits={"cpu": "500m", "memory": "512Mi"},
                runtime_envs=runtime_envs, execd_auth_enabled=auth,
            ),
            status=SnapshotStatusRecord(state=SnapshotState.READY),
        )
        repo.create(record)
        body = {
            "snapshotId": record.id, "timeout": 600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
        }
        if runtime_init:
            body["extensions"] = {"bootstrap.execd.runtime-init": "enable"}
        return body

    try:
        yield publish
    finally:
        snapshots.close()


@pytest.fixture
def snapshot_token_manager(http_fsb, tmp_path):
    _, _, service = http_fsb
    key_file = tmp_path / "snapshot-execd-keys.json"
    key_file.write_text(json.dumps({
        "active": "v1", "keys": {"v1": base64.b64encode(b"a" * 32).decode()},
    }))
    service._app_config.execd = ExecdConfig(auth_signing_key_file=str(key_file))
    service._execd_token_manager = ExecdTokenManager(service._app_config.execd)
    service._app_config.ingress = _gateway_config()
    return service._execd_token_manager


@pytest.mark.parametrize("mode", ["full", "rootfsOnly"])
@pytest.mark.parametrize("resource_aware", [False, True], ids=["legacy", "resource-aware"])
@pytest.mark.parametrize("image", ["native-source", "oci://registry.example.com/snapshot@sha256:" + "a" * 64], ids=["native", "oci"])
def test_snapshot_clones_rebind_tokens_without_source_cr(
    http_fsb, fsb_restore, snapshot_token_manager, mode, resource_aware, image,
):
    client, fake, service = http_fsb
    fake.pools[_DEFAULT_POOL] = _pool_cr(
        resource_aware=resource_aware, handlers=("egress", "runtime-init"),
    )
    body = fsb_restore(mode=mode, image=image, runtime_envs={"SECRET": "captured-secret"}, auth=True)
    if mode == "rootfsOnly" and resource_aware:
        body["resourceLimits"] = {"memory": "2Gi"}
    source_verifier = snapshot_token_manager.mint_env_value(nonce="source")
    source_token = snapshot_token_manager.resolve_raw_token(source_verifier)
    source_hash = "sha256:" + hashlib.sha256(source_token.encode()).hexdigest()
    tokens = {source_token}
    sandbox_ids = {"deleted-source"}
    assert not fake.crs

    with patch.object(snapshot_token_manager, "mint_env_value", wraps=snapshot_token_manager.mint_env_value) as mint:
        for _ in range(2):
            response = client.post("/v1/sandboxes", json=body)
            assert response.status_code == 202, response.text
            sandbox_id = response.json()["id"]
            assert sandbox_id not in sandbox_ids
            sandbox_ids.add(sandbox_id)
            create = fake.last_create
            assert create.request_id == sandbox_id
            assert create.image == image
            assert not create.envs
            assert [b.handler for b in create.action_bindings] == ["egress", "runtime-init"]
            init_input = create.action_bindings[1].input
            payload = json.loads(init_input)
            assert payload == {
                "sandboxId": sandbox_id, "generation": 1,
                "entrypointPolicy": "keep", "preserveRuntimeState": True,
                "envs": {"SECRET": "captured-secret"},
                "accessTokenHash": payload["accessTokenHash"],
                "accessTokenVerifier": payload["accessTokenVerifier"],
            }
            assert source_verifier not in init_input
            assert source_hash not in init_input
            if mode == "rootfsOnly" and resource_aware:
                assert fake.rootfs_request.create == create
                assert create.resources.limits.memory == "2Gi"
                assert fake.rootfs_request.source_limits.memory == "512Mi"
            else:
                assert fake.rootfs_request is None
            endpoint = client.get(f"/v1/sandboxes/{sandbox_id}/endpoints/44772")
            assert endpoint.status_code == 200
            headers = endpoint.json()["headers"]
            token = headers[OPEN_SANDBOX_EXECD_ACCESS_TOKEN_HEADER]
            assert token not in tokens
            tokens.add(token)
            assert payload["accessTokenHash"] == "sha256:" + hashlib.sha256(token.encode()).hexdigest()
            assert snapshot_token_manager.resolve_raw_token(payload["accessTokenVerifier"]) == token
            assert token not in init_input
            assert headers["OpenSandbox-Ingress-To"].startswith("f1.")
            for port in (8080, 18080):
                other = client.get(f"/v1/sandboxes/{sandbox_id}/endpoints/{port}")
                assert other.status_code == 200
                assert OPEN_SANDBOX_EXECD_ACCESS_TOKEN_HEADER not in (other.json().get("headers") or {})
            public_responses = [response, client.get(f"/v1/sandboxes/{sandbox_id}"),
                                client.get(f"/v1/snapshots/{body['snapshotId']}")]
            for public in public_responses:
                assert public.status_code in (200, 202)
                for private in ("captured-secret", "runtime_envs", "runtimeEnvs", "execd_auth_enabled",
                                "execdAuthEnabled", "resolved_snapshot", "accessToken", source_token,
                                token, source_verifier, payload["accessTokenVerifier"]):
                    assert private not in public.text
        assert mint.call_count == 2

    bindings = deepcopy(fake.crs[("ns-1", sandbox_id)]["spec"]["actionBindings"])
    with patch.object(snapshot_token_manager, "mint_env_value", side_effect=AssertionError("must not remint")):
        assert client.post(f"/v1/sandboxes/{sandbox_id}/pause").status_code == 202
        assert client.post(f"/v1/sandboxes/{sandbox_id}/resume").status_code == 202
        assert client.get(f"/v1/sandboxes/{sandbox_id}/endpoints/44772").json() == endpoint.json()
    assert fake.crs[("ns-1", sandbox_id)]["spec"]["actionBindings"] == bindings
    assert fake.resume_requests[0].sandbox.expected_uid == f"uid-{sandbox_id}"
    previous = get_current_tenant()
    set_current_tenant(TenantEntry(name="other", namespace="other"))
    try:
        denied = client.get(f"/v1/sandboxes/{sandbox_id}/endpoints/44772", headers={"X-Namespace": "ns-1"})
    finally:
        set_current_tenant(previous)
    assert denied.status_code == 404
    assert token not in denied.text


@pytest.mark.parametrize("mode", ["full", "rootfsOnly"])
@pytest.mark.parametrize("resource_aware", [False, True], ids=["legacy", "resource-aware"])
@pytest.mark.parametrize("captured,override,expected", [
    ({}, None, {}),
    ({}, {}, {}),
    ({"BASE": "kept"}, {}, {"BASE": "kept"}),
    ({}, {"NEW": "你好"}, {"NEW": "你好"}),
    ({"BASE": "kept", "VALUE": "old", "EMPTY": "old"},
     {"VALUE": "新值", "EMPTY": ""}, {"BASE": "kept", "VALUE": "新值", "EMPTY": ""}),
])
def test_snapshot_runtime_env_merge_and_identity_binding(
    http_fsb, fsb_restore, mode, resource_aware, captured, override, expected,
):
    client, fake, service = http_fsb
    assert service._execd_token_manager is None
    service._app_config.ingress = _gateway_config()
    fake.pools[_DEFAULT_POOL] = _pool_cr(
        resource_aware=resource_aware, handlers=("egress", "runtime-init"),
    )
    body = fsb_restore(mode=mode, runtime_envs=captured)
    if override is not None:
        body["env"] = override
    sandbox_ids = {"deleted-source", body["snapshotId"]}
    for _ in range(2):
        response = client.post("/v1/sandboxes", json=body)
        assert response.status_code == 202, response.text
        sandbox_id = response.json()["id"]
        assert sandbox_id not in sandbox_ids
        sandbox_ids.add(sandbox_id)
        create = fake.last_create
        assert create.request_id == sandbox_id
        assert not create.envs
        assert [b.handler for b in create.action_bindings] == ["egress", "runtime-init"]
        assert json.loads(create.action_bindings[1].input) == {
            "sandboxId": sandbox_id, "generation": 1,
            "entrypointPolicy": "keep", "preserveRuntimeState": True, "envs": expected,
        }
        if mode == "rootfsOnly" and resource_aware:
            assert fake.rootfs_request.create == create
        else:
            assert fake.rootfs_request is None
        endpoint = client.get(f"/v1/sandboxes/{sandbox_id}/endpoints/44772")
        assert endpoint.status_code == 200
        assert OPEN_SANDBOX_EXECD_ACCESS_TOKEN_HEADER not in endpoint.json()["headers"]


@pytest.mark.parametrize("source,inherited", [
    ("template", False), ("full", False), ("rootfsOnly", False),
    ("full", True), ("rootfsOnly", True),
])
@pytest.mark.parametrize("env", [{"A\x00B": "value"}, {"A": "private\x00value"}])
def test_runtime_init_rejects_nul_env_before_fastpath(
    http_fsb, fsb_restore, template_artifact, source, inherited, env,
):
    client, fake, _ = http_fsb
    fake.pools[_DEFAULT_POOL] = _pool_cr(handlers=("egress", "runtime-init"))
    body = template_artifact if source == "template" else fsb_restore(
        mode=source, runtime_envs=env if inherited else {},
    )
    if not inherited:
        body["env"] = env
    response = client.post("/v1/sandboxes", json=body)
    assert response.status_code == 400
    assert "NUL" in response.text
    assert "private" not in response.text
    assert fake.last_create is None
    assert fake.rootfs_request is None


@pytest.mark.parametrize("rbac_fallback", [False, True])
@pytest.mark.parametrize("source,reason", [
    (source, reason)
    for source in ("template", "full", "rootfsOnly")
    for reason in ("identity-only", "captured", "request", "signing")
    if source != "template" or reason != "captured"
])
def test_runtime_init_requires_pool_capability(
    http_fsb, fsb_restore, snapshot_token_manager, template_artifact, rbac_fallback, source, reason,
):
    client, fake, service = http_fsb
    if reason != "signing":
        service._execd_token_manager = None
    body = template_artifact if source == "template" else fsb_restore(
        mode=source, runtime_envs={"BASE": "value"} if reason == "captured" else {},
    )
    if reason == "request":
        body["env"] = {"NEW": "value"}
    if rbac_fallback:
        fake.pools[_DEFAULT_POOL] = _pool_cr(handlers=("egress", "runtime-init"))
        api = service._kubernetes_client()._custom_objects_api
        serve_cr = api.get_namespaced_custom_object.side_effect

        def forbid_pool(**kwargs):
            if kwargs["plural"] == "sandboxpools":
                raise ApiException(status=403, reason="Forbidden")
            return serve_cr(**kwargs)

        api.get_namespaced_custom_object.side_effect = forbid_pool
    with patch.object(snapshot_token_manager, "mint_env_value", wraps=snapshot_token_manager.mint_env_value) as mint:
        response = client.post("/v1/sandboxes", json=body)
    assert response.status_code == 400
    assert "runtime-init" in response.text
    assert fake.last_create is None
    assert fake.rootfs_request is None
    assert fake.last_get is None
    assert fake.get_pool_calls == int(rbac_fallback)
    mint.assert_not_called()


@pytest.mark.parametrize("mode", ["full", "rootfsOnly"])
@pytest.mark.parametrize("captured", [None, {}])
def test_authenticated_snapshot_requires_signing_before_capability_check(http_fsb, fsb_restore, mode, captured):
    client, fake, _ = http_fsb
    body = fsb_restore(mode=mode, runtime_envs=captured, auth=True)
    # Wire fields must not suppress the persisted authentication requirement.
    body.update({"_resolved_snapshot_execd_auth_enabled": False, "resolvedSnapshotExecdAuthEnabled": False})
    response = client.post("/v1/sandboxes", json=body)
    assert response.status_code == 503
    assert response.json()["detail"]["code"] == "FSB::API_ERROR"
    assert "signing keys" in response.text
    assert fake.last_create is None
    assert fake.rootfs_request is None


@pytest.mark.parametrize("mode", ["full", "rootfsOnly"])
@pytest.mark.parametrize("reason", ["identity-only", "request", "signing"])
def test_legacy_snapshot_unknown_env_cannot_be_cleared_or_forged(
    http_fsb, fsb_restore, snapshot_token_manager, mode, reason,
):
    client, fake, service = http_fsb
    fake.pools[_DEFAULT_POOL] = _pool_cr(handlers=("egress", "runtime-init"))
    body = fsb_restore(mode=mode, runtime_envs=None)
    body.update({"_resolved_snapshot_runtime_envs": {}, "resolvedSnapshotRuntimeEnvs": {}})
    if reason != "signing":
        service._execd_token_manager = None
    if reason == "request":
        body["env"] = {"NEW": "value"}
    response = client.post("/v1/sandboxes", json=body)
    assert response.status_code == 400
    assert "capture a new snapshot" in response.text
    assert fake.last_create is None
    assert fake.rootfs_request is None


@pytest.mark.parametrize("mode", ["full", "rootfsOnly"])
@pytest.mark.parametrize("failure", [grpc.StatusCode.FAILED_PRECONDITION, grpc.StatusCode.UNAVAILABLE])
@pytest.mark.parametrize("source_auth", [False, True])
def test_snapshot_create_failure_preserves_single_mint_and_original_binding(
    http_fsb, fsb_restore, snapshot_token_manager, mode, failure, source_auth,
):
    client, fake, _ = http_fsb
    fake.pools[_DEFAULT_POOL] = _pool_cr(resource_aware=True, handlers=("egress", "runtime-init"))
    body = fsb_restore(mode=mode, runtime_envs={}, auth=source_auth)
    fake.abort_create_with = failure
    with patch.object(snapshot_token_manager, "mint_env_value", wraps=snapshot_token_manager.mint_env_value) as mint:
        response = client.post("/v1/sandboxes", json=body)
        mint.assert_called_once_with()
        create = fake.last_create
        original = [{"handler": b.handler, "input": b.input} for b in create.action_bindings]
        assert fake.crs[("ns-1", create.request_id)]["spec"]["actionBindings"] == original
        payload = json.loads(original[1]["input"])
        assert payload["envs"] == {}
        assert payload["sandboxId"] == create.request_id
        assert payload["generation"] == 1
        if failure == grpc.StatusCode.FAILED_PRECONDITION:
            assert response.status_code == 409
            assert fake.last_get is None
        else:
            assert response.status_code == 202, response.text
            assert response.json()["id"] == create.request_id
            assert fake.last_get.sandbox.namespaced_name.name == create.request_id
            endpoint = client.get(f"/v1/sandboxes/{create.request_id}/endpoints/44772")
            assert endpoint.status_code == 200
            assert endpoint.json()["headers"][OPEN_SANDBOX_EXECD_ACCESS_TOKEN_HEADER] == (
                snapshot_token_manager.resolve_raw_token(payload["accessTokenVerifier"])
            )
        mint.assert_called_once_with()
        assert fake.crs[("ns-1", create.request_id)]["spec"]["actionBindings"] == original
        assert len(fake.sandboxes) == 1


@pytest.mark.parametrize("namespace", [None, "other"])
def test_snapshot_restore_rejects_foreign_or_unowned_record(http_fsb, fsb_restore, snapshot_token_manager, namespace):
    client, fake, _ = http_fsb
    body = fsb_restore(namespace=namespace, runtime_envs={}, auth=True)
    previous = get_current_tenant()
    set_current_tenant(TenantEntry(name="tenant", namespace="ns-1"))
    try:
        with patch.object(snapshot_token_manager, "mint_env_value", wraps=snapshot_token_manager.mint_env_value) as mint:
            response = client.post("/v1/sandboxes", json=body, headers={"X-Namespace": namespace or ""})
            mint.assert_not_called()
    finally:
        set_current_tenant(previous)
    assert response.status_code == 404
    assert response.json()["detail"]["code"] == "SNAPSHOT::NOT_FOUND"
    assert fake.last_create is None
    assert fake.rootfs_request is None


@pytest.mark.parametrize("mode", ["full", "rootfsOnly"])
def test_snapshot_restore_still_rejects_pool_ref(http_fsb, fsb_restore, mode):
    client, fake, _ = http_fsb
    body = fsb_restore(mode=mode, runtime_envs={})
    body["extensions"] = {"poolRef": "default-pool"}
    response = client.post("/v1/sandboxes", json=body)
    assert response.status_code == 422
    assert "snapshotId cannot be used together with poolRef" in response.text
    assert fake.last_create is None


def test_plain_image_create_does_not_mint_snapshot_token(http_fsb, snapshot_token_manager):
    client, fake, _ = http_fsb
    with patch.object(snapshot_token_manager, "mint_env_value", side_effect=AssertionError("not a snapshot")):
        response = client.post("/v1/sandboxes", json={
            "image": {"uri": "python:3.11"}, "entrypoint": ["sleep", "600"], "timeout": 600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"}, "env": {"PLAIN": "value"},
            "_resolved_snapshot_runtime_envs": {"FORGED": "value"},
            "_resolved_snapshot_execd_auth_enabled": True,
        })
    assert response.status_code == 202, response.text
    assert dict(fake.last_create.envs) == {"PLAIN": "value"}
    assert [b.handler for b in fake.last_create.action_bindings] == ["egress"]


def test_template_and_legacy_snapshot_without_extension_skip_runtime_init(
    http_fsb, template_artifact, fsb_restore, snapshot_token_manager,
):
    client, fake, _ = http_fsb
    fake.pools[_DEFAULT_POOL] = _pool_cr(handlers=("egress",))
    with patch.object(snapshot_token_manager, "mint_env_value", side_effect=AssertionError("must not mint")):
        tpl_resp = client.post("/v1/sandboxes", json={"templateId": template_artifact["templateId"], "timeout": 3600})
        assert tpl_resp.status_code == 202, tpl_resp.text
        assert [b.handler for b in fake.last_create.action_bindings] == ["egress"]

        snap_body = fsb_restore(runtime_envs=None, auth=False, runtime_init=False)
        snap_resp = client.post("/v1/sandboxes", json=snap_body)
        assert snap_resp.status_code == 202, snap_resp.text
        assert [b.handler for b in fake.last_create.action_bindings] == ["egress"]


def test_rootfs_http_forwards_partial_limits_to_distinct_rpc(http_fsb, monkeypatch):
    from opensandbox_server.services.k8s.snapshot_runtime import build_public_snapshot_name
    from opensandbox_server.services.snapshot_models import (
        SnapshotRecord, SnapshotRestoreConfig, SnapshotState, SnapshotStatusRecord,
    )

    client, fake, _ = http_fsb
    fake.pools[_DEFAULT_POOL] = _pool_cr(resource_aware=True, handlers=("egress", "runtime-init"))
    record = SnapshotRecord(
        id="snap-size", source_sandbox_id="old", mode="rootfsOnly",
        restore_config=SnapshotRestoreConfig(backend="fsb", image="native-source", runtime_envs={},
                                             limits={"cpu": "500m", "memory": "1Gi"}),
        status=SnapshotStatusRecord(state=SnapshotState.READY),
    )
    repo = Mock()
    repo.get.return_value = record
    monkeypatch.setattr("opensandbox_server.services.snapshot_restore.get_snapshot_repository", lambda: repo)
    data = {"snapshotId": record.id, "timeout": 600, "resourceLimits": {"memory": "2Gi"}}
    response = client.post("/v1/sandboxes", json=data, headers={"OPEN-SANDBOX-API-KEY": "x"})
    assert response.status_code == 202, response.text
    assert fake.rootfs_request.snapshot_name == build_public_snapshot_name(record.id)
    assert fake.rootfs_request.source_limits.cpu == "500m"
    assert fake.rootfs_request.create.resources.limits.cpu == ""
    assert fake.rootfs_request.create.resources.limits.memory == "2Gi"
    del data["resourceLimits"]
    response = client.post("/v1/sandboxes", json=data, headers={"OPEN-SANDBOX-API-KEY": "x"})
    assert response.status_code == 202, response.text
    assert not fake.rootfs_request.create.HasField("resources")

    fake.rootfs_rpc_unavailable = True
    response = client.post("/v1/sandboxes", json=data, headers={"OPEN-SANDBOX-API-KEY": "x"})
    assert response.status_code == 503
    assert "upgrade fast-sandbox" in response.text

    record.mode = "full"
    response = client.post("/v1/sandboxes", json=data, headers={"OPEN-SANDBOX-API-KEY": "x"})
    assert response.status_code == 400
    assert response.json()["detail"]["code"] == "SANDBOX::INVALID_PARAMETER"


@pytest.mark.parametrize("is_oci", [True, False], ids=["oci", "native-s3"])
def test_rootfs_http_uses_artifact_source_when_manifest_metadata_is_persisted(
    http_fsb, monkeypatch, is_oci: bool
):
    from opensandbox_server.services.snapshot_models import (
        SnapshotRecord,
        SnapshotRestoreConfig,
        SnapshotState,
        SnapshotStatusRecord,
    )

    client, fake, _ = http_fsb
    fake.pools[_DEFAULT_POOL] = _pool_cr(resource_aware=True, handlers=("egress", "runtime-init"))
    digest = "b" * 64
    manifest_ref = (
        f"oci://registry.example.com/snapshots@sha256:{digest}"
        if is_oci
        else "s3://snapshots-bucket/osb-snap-art/manifest.json"
    )
    image = manifest_ref if is_oci else "osb-snap-art"
    record = SnapshotRecord(
        id="snap-art",
        source_sandbox_id="fsb-old",
        mode="rootfsOnly",
        restore_config=SnapshotRestoreConfig(
            backend="fsb",
            image=image,
            runtime_envs={},
            limits={"cpu": "500m", "memory": "1Gi"},
            manifest_ref=manifest_ref,
            artifact_digest=digest,
            fsb_snapshot_id="pair-art",
            pool_ref="pool-a",
        ),
        status=SnapshotStatusRecord(state=SnapshotState.READY),
    )
    repo = Mock()
    repo.get.return_value = record
    monkeypatch.setattr(
        "opensandbox_server.services.snapshot_restore.get_snapshot_repository",
        lambda: repo,
    )

    response = client.post(
        "/v1/sandboxes",
        json={"snapshotId": record.id, "timeout": 600, "resourceLimits": {"cpu": "2"}},
        headers={"OPEN-SANDBOX-API-KEY": "x"},
    )
    assert response.status_code == 202, response.text
    assert fake.rootfs_request.WhichOneof("source") == "artifact"
    assert fake.rootfs_request.artifact.manifest_ref == manifest_ref
    assert fake.rootfs_request.artifact.artifact_digest == digest
    assert fake.rootfs_request.snapshot_name == ""
    assert fake.rootfs_request.create.image == image
    assert fake.rootfs_request.source_limits.cpu == "500m"
    assert fake.rootfs_request.source_limits.memory == "1Gi"
    assert fake.rootfs_request.create.resources.limits.cpu == "2"
    assert fake.rootfs_request.create.resources.limits.memory == ""

    from opensandbox_server.services.k8s.snapshot_runtime import build_public_snapshot_name

    # Rolling-upgrade compatibility: an older (< #463) FastPath peer rejecting artifact
    # falls back once to snapshot_name.
    fake.reject_rootfs_artifact_source = True
    fallback_response = client.post(
        "/v1/sandboxes",
        json={"snapshotId": record.id, "timeout": 600, "resourceLimits": {"cpu": "2"}},
        headers={"OPEN-SANDBOX-API-KEY": "x"},
    )
    assert fallback_response.status_code == 202, fallback_response.text
    assert fake.rejected_artifact_request.WhichOneof("source") == "artifact"
    assert fake.rootfs_request.WhichOneof("source") == "snapshot_name"
    assert fake.rootfs_request.snapshot_name == build_public_snapshot_name(record.id)


def test_rootfs_http_legacy_pool_falls_back_to_standard_create_and_rejects_overrides(
    http_fsb, monkeypatch
):
    from opensandbox_server.services.snapshot_models import (
        SnapshotRecord,
        SnapshotRestoreConfig,
        SnapshotState,
        SnapshotStatusRecord,
    )

    client, fake, _ = http_fsb
    fake.pools[_DEFAULT_POOL] = _pool_cr(handlers=("egress", "runtime-init"))
    record = SnapshotRecord(
        id="snap-legacy",
        source_sandbox_id="old",
        mode="rootfsOnly",
        restore_config=SnapshotRestoreConfig(
            backend="fsb",
            image="native-source",
            runtime_envs={},
            limits={"cpu": "500m", "memory": "512Mi"},
        ),
        status=SnapshotStatusRecord(state=SnapshotState.READY),
    )
    repo = Mock()
    repo.get.return_value = record
    monkeypatch.setattr(
        "opensandbox_server.services.snapshot_restore.get_snapshot_repository", lambda: repo
    )

    # Matching limits on a LegacySlot pool must use standard CreateSandbox.
    matching = {
        "snapshotId": record.id,
        "timeout": 600,
        "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
    }
    response = client.post("/v1/sandboxes", json=matching, headers={"OPEN-SANDBOX-API-KEY": "x"})
    assert response.status_code == 202, response.text
    assert fake.rootfs_request is None
    assert fake.last_create is not None
    assert fake.last_create.image == "native-source"
    assert not fake.last_create.HasField("resources")

    # Omitting resourceLimits on a LegacySlot pool also falls back to standard CreateSandbox.
    omitted = {"snapshotId": record.id, "timeout": 600}
    response = client.post("/v1/sandboxes", json=omitted, headers={"OPEN-SANDBOX-API-KEY": "x"})
    assert response.status_code == 202, response.text
    assert fake.rootfs_request is None

    # Requesting a CPU/memory override on a LegacySlot pool must still be rejected.
    override = {
        "snapshotId": record.id,
        "timeout": 600,
        "resourceLimits": {"memory": "2Gi"},
    }
    response = client.post("/v1/sandboxes", json=override, headers={"OPEN-SANDBOX-API-KEY": "x"})
    assert response.status_code == 400, response.text
    assert fake.rootfs_request is None


@pytest.mark.asyncio
async def test_fsb_post_create_and_lifecycle_endpoint_resolves_on_event_loop_before_status_converges(
    http_fsb, tmp_path, monkeypatch, template_artifact
):
    from opensandbox_server.services.constants import OPEN_SANDBOX_SECURE_ACCESS_HEADER

    client, fake, fsb = http_fsb
    key_file = tmp_path / "execd-keys.json"
    key_file.write_text(
        json.dumps({"active": "v1", "keys": {"v1": base64.b64encode(b"a" * 32).decode()}})
    )
    fsb._app_config.execd = ExecdConfig(auth_signing_key_file=str(key_file))
    fsb._execd_token_manager = ExecdTokenManager(fsb._app_config.execd)
    fsb._app_config.ingress = _gateway_config("header")
    fake.pools[_DEFAULT_POOL] = _pool_cr(handlers=("egress", "runtime-init"))

    service = CompositeSandboxService(Mock(spec=KubernetesSandboxService), fsb)
    monkeypatch.setattr(lifecycle, "sandbox_service", service)

    # Sync the sandboxes informer before create (mirrors steady-state server operation).
    informer = fsb._kubernetes_client()._get_informer(
        "sandbox.fast.io", "v1alpha2", "sandboxes", "ns-1"
    )
    assert informer._full_resync()
    api = _annotation_api(fsb)

    patch_seq = 0

    def patch_cr(**kw):
        nonlocal patch_seq
        patch_seq += 1
        patched = deepcopy(fake.crs[(kw["namespace"], kw["name"])])
        patched["metadata"].setdefault("annotations", {}).update(
            kw["body"]["metadata"]["annotations"]
        )
        patched["metadata"]["resourceVersion"] = f"2-idle-{patch_seq}"
        fake.crs[(kw["namespace"], kw["name"])] = deepcopy(patched)
        return patched

    api.patch_namespaced_custom_object.side_effect = patch_cr

    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=client.app), base_url="http://test"
    ) as session:
        created = await session.post(
            "/v1/sandboxes",
            json={
                **template_artifact,
                "secureAccess": True,
                "lifecycle": {"idlePolicy": {"idleTimeoutSeconds": 300, "onIdle": "pause"}},
            },
        )
        assert created.status_code == 202, created.text
        sandbox_id = created.json()["id"]

        # Simulate WATCH delivering the initial spec-only ADDED CR before the
        # fast-sandbox controller asynchronously patches /status Ready=True.
        spec_only = deepcopy(fake.crs[("ns-1", sandbox_id)])
        spec_only["status"] = {}
        informer._handle_event({"type": "ADDED", "object": spec_only})
        assert informer.get_if_synced(sandbox_id) is None

        gets_before = api.get_namespaced_custom_object.call_count

        # Exhaust the only worker token so any run_in_threadpool fallback would deadlock.
        limiter = anyio.to_thread.current_default_thread_limiter()
        original = limiter.total_tokens
        limiter.total_tokens = 1
        try:
            async with limiter:
                execd_ep = await asyncio.wait_for(
                    session.get(f"/v1/sandboxes/{sandbox_id}/endpoints/44772"), timeout=2
                )
                app_ep = await asyncio.wait_for(
                    session.get(f"/v1/sandboxes/{sandbox_id}/endpoints/8080"), timeout=2
                )
        finally:
            limiter.total_tokens = original

        assert api.get_namespaced_custom_object.call_count == gets_before
        assert execd_ep.status_code == 200
        assert OPEN_SANDBOX_EXECD_ACCESS_TOKEN_HEADER in execd_ep.json()["headers"]
        assert OPEN_SANDBOX_SECURE_ACCESS_HEADER in execd_ep.json()["headers"]
        assert app_ep.status_code == 200
        assert OPEN_SANDBOX_SECURE_ACCESS_HEADER in app_ep.json()["headers"]
        assert OPEN_SANDBOX_EXECD_ACCESS_TOKEN_HEADER not in app_ep.json()["headers"]

        # Pause also installs a /status confirmation barrier; endpoint lookup still hits cache.
        paused = await session.post(f"/v1/sandboxes/{sandbox_id}/pause")
        assert paused.status_code == 202
        assert informer.get_if_synced(sandbox_id) is None
        gets_before = api.get_namespaced_custom_object.call_count
        paused_ep = await session.get(f"/v1/sandboxes/{sandbox_id}/endpoints/44772")
        assert paused_ep.status_code == 200
        assert api.get_namespaced_custom_object.call_count == gets_before

        # Delete installs a non-immutable-preserving barrier so get_cached_endpoint falls back.
        deleted = await session.delete(f"/v1/sandboxes/{sandbox_id}")
        assert deleted.status_code == 204
        assert fsb.get_cached_endpoint(sandbox_id, 44772) is None

        # Verify linearizable 404 when only a concrete resourceVersion token is pending
        # (e.g., after an idle-activity annotation patch) and the sandbox expires externally.
        created2 = await session.post(
            "/v1/sandboxes",
            json={
                **template_artifact,
                "secureAccess": True,
                "lifecycle": {"idlePolicy": {"idleTimeoutSeconds": 300, "onIdle": "pause"}},
            },
        )
        assert created2.status_code == 202, created2.text
        sandbox_id2 = created2.json()["id"]
        ready_cr2 = deepcopy(fake.crs[("ns-1", sandbox_id2)])
        informer._handle_event({"type": "ADDED", "object": ready_cr2})
        assert informer.get_if_synced(sandbox_id2) is not None

        patched_resp = await session.patch(
            f"/v1/sandboxes/{sandbox_id2}/metadata", json={"env": "prod"}
        )
        assert patched_resp.status_code == 200, patched_resp.text
        patched_cr2 = deepcopy(fake.crs[("ns-1", sandbox_id2)])
        assert list(informer._pending_writes[sandbox_id2]) == [
            patched_cr2["metadata"]["resourceVersion"]
        ]
        assert (await session.get(f"/v1/sandboxes/{sandbox_id2}/endpoints/44772")).status_code == 200

        # Sandbox expires externally while WATCH lags; live GET /v1/sandboxes/{id} sees 404,
        # and subsequent endpoint lookup must also return 404 (even if delayed MODIFIED arrives).
        fake.crs.pop(("ns-1", sandbox_id2))
        assert (await session.get(f"/v1/sandboxes/{sandbox_id2}")).status_code == 404
        assert (await session.get(f"/v1/sandboxes/{sandbox_id2}/endpoints/44772")).status_code == 404
        informer._handle_event({"type": "MODIFIED", "object": patched_cr2})
        assert (await session.get(f"/v1/sandboxes/{sandbox_id2}/endpoints/44772")).status_code == 404


def test_fsb_standalone_service_shares_k8s_client_and_warms_sandbox_informer(
    monkeypatch, fastpath_tls
):
    from opensandbox_server.api.schema import CreateSandboxRequest, ImageSpec, ResourceLimits

    ca, key = fastpath_tls
    fake = _FakeFastPathService()
    grpc_server = grpc.server(futures.ThreadPoolExecutor(max_workers=2))
    pb2_grpc.add_FastPathServiceServicer_to_server(fake, grpc_server)
    port = grpc_server.add_secure_port(
        "127.0.0.1:0", grpc.ssl_server_credentials([(key.read_bytes(), ca.read_bytes())])
    )
    grpc_server.start()
    monkeypatch.setattr(WorkloadInformer, "start", lambda self: None)

    api = Mock(spec=CustomObjectsApi)
    fake.pools[_DEFAULT_POOL] = _pool_cr(handlers=("egress", "runtime-init"))
    api.get_namespaced_custom_object.side_effect = lambda **kw: deepcopy(
        (fake.pools if kw["plural"] == "sandboxpools" else fake.crs)[(kw["namespace"], kw["name"])]
    )
    api.list_namespaced_custom_object.return_value = {"metadata": {"resourceVersion": "1"}, "items": []}

    monkeypatch.setattr(K8sClient, "_load_config", lambda self: None)
    monkeypatch.setattr(
        "opensandbox_server.services.k8s.client.client.CustomObjectsApi",
        lambda *a, **kw: api,
    )
    config = AppConfig(
        runtime=RuntimeConfig(type="kubernetes", execd_image="ghcr.io/opensandbox/execd:latest"),
        kubernetes=KubernetesRuntimeConfig(
            namespace="ns-1", fastpath_resource_pool=_DEFAULT_POOL[1]
        ),
    )
    fastpath = FastPathClient(
        endpoint=f"127.0.0.1:{port}",
        token_source=Mock(token=lambda: "test-caller"),
        tls_ca_file=str(ca),
    )
    service = FastSandboxService(config, fastpath_client=fastpath)
    try:
        req = CreateSandboxRequest(
            image=ImageSpec(uri="python:3.11"),
            entrypoint=["sleep", "60"],
            timeout=600,
            resourceLimits=ResourceLimits({"cpu": "500m", "memory": "512Mi"}),
        )
        asyncio.run(service.create_sandbox(req))
        assert service._k8s_client is not None
        assert service._cr_reader._ready_client() is service._k8s_client
        assert (
            service._k8s_client._lookup_informer(
                "sandbox.fast.io", "v1alpha2", "sandboxes", "ns-1"
            )
            is not None
        )
    finally:
        service.close()
        grpc_server.stop(None)
