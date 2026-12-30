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

"""Focused tests for the FastPath v2 gRPC adapter (sync and grpc.aio async paths)."""

import asyncio
from concurrent import futures
from types import SimpleNamespace
import json
from pathlib import Path
from threading import Barrier, Event, Thread
from unittest.mock import AsyncMock, Mock

import grpc
import pytest

from opensandbox_server.services.fast_sandbox import fastpath_client
from opensandbox_server.services.fast_sandbox.fastpath_client import (
    FastPathClient,
    FastPathConflict,
    FastPathError,
    FastPathFailedPrecondition,
    FastPathInvalidArgument,
    FastPathNotFound,
    FastPathResourceExhausted,
    FastPathUnavailable,
    component_target,
    namespaced_reference,
    port_target,
)
from opensandbox_server.services.fast_sandbox.generated import fastpath_pb2 as pb2
from opensandbox_server.services.fast_sandbox.generated import fastpath_pb2_grpc as pb2_grpc


def _sandbox(name: str = "sbx-1") -> pb2.SandboxInfo:
    return pb2.SandboxInfo(
        identity=pb2.SandboxIdentity(uid=f"uid-{name}", name=name, namespace="ns-1"),
        applied_generation=3,
        runtime=pb2.RuntimeInfo(state=pb2.RUNTIME_STATE_READY),
        data_plane=pb2.DataPlaneInfo(state=pb2.DATA_PLANE_STATE_READY),
        ready=True,
    )


class _FakeFastPathService(pb2_grpc.FastPathServiceServicer):
    def __init__(self):
        self.created: list[pb2.CreateSandboxRequest] = []
        self.last_get: pb2.GetSandboxRequest | None = None
        self.last_delete: pb2.DeleteRequest | None = None
        self.updates: list[pb2.UpdateSandboxRequest] = []
        self.last_list: pb2.ListSandboxesRequest | None = None
        self.last_resolve: pb2.ResolveEndpointRequest | None = None
        self.get_error: grpc.StatusCode | None = None
        self.create_time_remaining: float | None = None
        self.pause_time_remaining: float | None = None
        self.last_pause: pb2.PauseSandboxRequest | None = None
        self.snapshot_create_time_remaining: float | None = None
        self.last_snapshot_create: pb2.CreateSandboxSnapshotRequest | None = None
        self.last_snapshot_get: pb2.GetSandboxSnapshotRequest | None = None
        self.last_snapshot_delete: pb2.DeleteSandboxSnapshotRequest | None = None
        self.last_manifest_delete: pb2.DeleteSnapshotManifestRequest | None = None
        self.snapshot_get_error: grpc.StatusCode | None = None
        self.manifest_delete_error: tuple[grpc.StatusCode, str] | None = None

    def CreateSandbox(self, request, context):
        self.created.append(request)
        self.create_time_remaining = context.time_remaining()
        return pb2.CreateSandboxResponse(
            sandbox=_sandbox(request.request_id),
            generation=3,
            completion=request.completion,
        )

    def GetSandbox(self, request, context):
        self.last_get = request
        if self.get_error is not None:
            context.abort(self.get_error, "scripted failure")
        return pb2.GetSandboxResponse(
            sandbox=_sandbox(request.sandbox.namespaced_name.name), generation=3
        )

    def DeleteSandbox(self, request, context):
        self.last_delete = request
        return pb2.DeleteResponse()

    def ListSandboxes(self, request, context):
        self.last_list = request
        return pb2.ListSandboxesResponse(
            items=[pb2.SandboxSummary(identity=_sandbox().identity, generation=3)]
        )

    def UpdateSandbox(self, request, context):
        self.updates.append(request)
        return pb2.UpdateSandboxResponse(sandbox=_sandbox().identity, committed_generation=4)

    def GetSandboxDiagnostics(self, request, context):
        return pb2.SandboxDiagnosticsResponse(sandbox=_sandbox(), assignment_state="assigned")

    def ResolveEndpoint(self, request, context):
        self.last_resolve = request
        return pb2.ResolveEndpointResponse(
            sandbox_uid="uid-sbx-1",
            endpoint=pb2.ResolvedEndpoint(component_name="execd", protocol="HTTP", port=44772),
            proxy_endpoint="http://sandbox-proxy:8080",
            route_generation=1,
            required_headers={"x-fast-sandbox-route-credential": "token-1"},
        )

    def GetPool(self, request, context):
        return pb2.PoolInfo(namespace=request.namespace, name=request.pool_name)

    def ListPools(self, request, context):
        return pb2.ListPoolsResponse(
            items=[pb2.PoolInfo(namespace=request.namespace, name="default-pool")]
        )

    def CreateSandboxSnapshot(self, request, context):
        self.last_snapshot_create = request
        self.snapshot_create_time_remaining = context.time_remaining()
        return pb2.CreateSandboxSnapshotResponse(
            snapshot=pb2.SandboxSnapshotInfo(
                identity=pb2.SandboxIdentity(uid="snap-uid", name=request.request_id),
                sandbox_name=request.sandbox.namespaced_name.name,
                template_name=request.template_name,
                phase=pb2.SNAPSHOT_PHASE_CREATING,
            )
        )

    def PauseSandbox(self, request, context):
        self.last_pause = request
        self.pause_time_remaining = context.time_remaining()
        info = _sandbox(request.sandbox.namespaced_name.name)
        info.runtime.state = pb2.RUNTIME_STATE_PUBLISHING
        info.checkpoint.publish_state = pb2.CHECKPOINT_PUBLISH_STATE_PUBLISHING
        return pb2.PauseSandboxResponse(sandbox=info, generation=4)

    def GetSandboxSnapshot(self, request, context):
        self.last_snapshot_get = request
        if self.snapshot_get_error is not None:
            context.abort(self.snapshot_get_error, "scripted snapshot failure")
        return pb2.GetSandboxSnapshotResponse(
            snapshot=pb2.SandboxSnapshotInfo(
                identity=pb2.SandboxIdentity(
                    uid="snap-uid", name=request.snapshot.name, namespace=request.snapshot.namespace
                ),
                template_name=request.snapshot.name,
                phase=pb2.SNAPSHOT_PHASE_SUCCEEDED,
                manifest_ref="s3://bucket/snapshots/index",
            )
        )

    def DeleteSandboxSnapshot(self, request, context):
        self.last_snapshot_delete = request
        return pb2.DeleteSandboxSnapshotResponse()

    def DeleteSnapshotManifest(self, request, context):
        self.last_manifest_delete = request
        if self.manifest_delete_error is not None:
            code, details = self.manifest_delete_error
            context.abort(code, details)
        return pb2.DeleteSnapshotManifestResponse()


@pytest.fixture
def client_and_server(fastpath_tls):
    ca, key = fastpath_tls
    cert, private = ca.read_bytes(), key.read_bytes()

    class RequireCredential(grpc.ServerInterceptor):
        def intercept_service(self, continuation, details):
            assert dict(details.invocation_metadata)["authorization"] == "Bearer test-caller"
            return continuation(details)

    service = _FakeFastPathService()
    server = grpc.server(futures.ThreadPoolExecutor(max_workers=4),
                         interceptors=[RequireCredential()])
    pb2_grpc.add_FastPathServiceServicer_to_server(service, server)
    port = server.add_secure_port("127.0.0.1:0", grpc.ssl_server_credentials([(private, cert)]))
    server.start()
    client = FastPathClient(endpoint=f"127.0.0.1:{port}",
                           token_source=SimpleNamespace(token=lambda: "test-caller"),
                           tls_ca_file=str(ca))
    try:
        yield client, service
    finally:
        client.close()
        server.stop(None)


@pytest.mark.parametrize("invalid_trust", ["wrong-name", "untrusted-ca"])
def test_tls_rejects_invalid_trust(client_and_server, invalid_trust):
    client, service = client_and_server
    if invalid_trust == "wrong-name":
        client._tls_server_name = "wrong-host.invalid"
    else:
        client._tls_ca_file = None
    client._timeout_seconds = 1
    with pytest.raises(FastPathUnavailable):
        client.get_sandbox("ns-1", "sbx-1")
    assert service.last_get is None


def test_ca_bundle_change_replaces_channel(client_and_server, tmp_path, fastpath_tls, monkeypatch):
    client, _ = client_and_server
    ca, _ = fastpath_tls
    bundle = tmp_path / "ca.pem"
    bundle.write_bytes(ca.read_bytes())
    client._tls_ca_file = str(bundle)
    client.get_sandbox("ns-1", "sbx-1")
    old_channel = client._channel
    read_bytes = Path.read_bytes
    reads = 0

    def counted_read_bytes(self):
        nonlocal reads
        reads += 1
        return read_bytes(self)

    monkeypatch.setattr(Path, "read_bytes", counted_read_bytes)
    client.get_sandbox("ns-1", "sbx-1")
    assert client._channel is old_channel
    assert reads == 0
    bundle.write_bytes(ca.read_bytes() + b"\n")
    client.get_sandbox("ns-1", "sbx-1")
    assert client._channel is not old_channel
    assert reads >= 1
    bundle.write_bytes(b"invalid PEM")
    with pytest.raises(FastPathUnavailable, match="CA bundle"):
        client.get_sandbox("ns-1", "sbx-1")


def test_lifecycle_requests_use_new_contract_and_fences(client_and_server):
    client, service = client_and_server
    create = pb2.CreateSandboxRequest(
        request_id="sbx-1",
        namespace="ns-1",
        image="python:3.11",
        pool_ref="default-pool",
        completion=pb2.CREATE_COMPLETION_READY,
    )

    created = client.create_sandbox(create, wait_timeout_millis=45000)
    fetched = client.get_sandbox("ns-1", "sbx-1", expected_uid="uid-sbx-1", expected_generation=3)
    client.update_expiration(
        "ns-1",
        "sbx-1",
        1750000000,
        expected_uid="uid-sbx-1",
        expected_generation=3,
    )
    client.update_metadata(
        "ns-1",
        "sbx-1",
        upsert={"team": "agents"},
        delete_keys=["old"],
        expected_uid="uid-sbx-1",
        expected_generation=3,
    )
    client.delete_sandbox("ns-1", "sbx-1", expected_uid="uid-sbx-1")

    assert created.sandbox.identity.name == "sbx-1"
    assert created.completion == pb2.CREATE_COMPLETION_READY
    assert service.created[0].image == "python:3.11"
    assert service.create_time_remaining is not None
    assert 45 < service.create_time_remaining <= 51  # deadline = wait + 5s headroom; allow gRPC observation jitter
    assert fetched.generation == 3
    assert service.last_get.sandbox.expected_uid == "uid-sbx-1"
    assert service.last_get.expected_generation == 3
    assert service.updates[0].sandbox.expected_uid == "uid-sbx-1"
    assert service.updates[0].expected_generation == 3
    assert service.updates[0].expires_at_unix_seconds == 1750000000
    assert service.updates[1].sandbox.expected_uid == "uid-sbx-1"
    assert service.updates[1].expected_generation == 3
    assert service.updates[1].metadata_upsert == {"team": "agents"}
    assert list(service.updates[1].metadata_delete_keys) == ["old"]
    assert service.last_delete.sandbox.expected_uid == "uid-sbx-1"


def test_list_diagnostics_endpoint_and_pool_calls(client_and_server):
    client, service = client_and_server

    listed = client.list_sandboxes(
        "ns-1", metadata={"team": "agents"}, page_size=10, page_token="tok"
    )
    diagnostics = client.get_sandbox_diagnostics("ns-1", "sbx-1")
    resolved = client.resolve_endpoint(
        namespaced_reference("ns-1", "sbx-1", expected_uid="uid-sbx-1"),
        component_target("execd"),
        expected_generation=3,
    )
    raw_target = port_target(8080)

    assert listed.items[0].identity.name == "sbx-1"
    assert service.last_list.namespace == "ns-1"
    assert service.last_list.metadata == {"team": "agents"}
    assert service.last_list.page_size == 10
    assert service.last_list.page_token == "tok"
    assert diagnostics.assignment_state == "assigned"
    assert resolved.endpoint.port == 44772
    assert service.last_resolve.sandbox.expected_uid == "uid-sbx-1"
    assert service.last_resolve.expected_generation == 3
    assert raw_target.port == 8080
    assert client.get_pool("ns-1", "default-pool").name == "default-pool"
    assert client.list_pools("ns-1").items[0].name == "default-pool"


def test_not_found_is_typed(client_and_server):
    client, service = client_and_server
    service.get_error = grpc.StatusCode.NOT_FOUND

    with pytest.raises(FastPathNotFound):
        client.get_sandbox("ns-1", "missing")


def test_snapshot_lifecycle_round_trip(client_and_server):
    client, service = client_and_server

    create_request = pb2.CreateSandboxSnapshotRequest(
        request_id="osb-snap-abc",
        sandbox=namespaced_reference("ns-1", "fsb-sbx-1"),
        template_name="osb-snap-abc",
    )
    create_request.metadata["opensandbox.io/snapshot-id"] = "snap-123"
    created = client.create_sandbox_snapshot(create_request)
    fetched = client.get_sandbox_snapshot("ns-1", "osb-snap-abc")
    client.delete_sandbox_snapshot("ns-1", "osb-snap-abc")

    assert created.snapshot.phase == pb2.SNAPSHOT_PHASE_CREATING
    assert service.last_snapshot_create.sandbox.namespaced_name.name == "fsb-sbx-1"
    assert service.last_snapshot_create.template_name == "osb-snap-abc"
    assert dict(service.last_snapshot_create.metadata) == {"opensandbox.io/snapshot-id": "snap-123"}
    assert fetched.snapshot.phase == pb2.SNAPSHOT_PHASE_SUCCEEDED
    assert fetched.snapshot.manifest_ref == "s3://bucket/snapshots/index"
    assert service.last_snapshot_get.snapshot.namespace == "ns-1"
    assert service.last_snapshot_get.snapshot.name == "osb-snap-abc"
    assert service.last_snapshot_delete.snapshot.namespaced_name.namespace == "ns-1"
    assert service.last_snapshot_delete.snapshot.namespaced_name.name == "osb-snap-abc"
    assert service.last_snapshot_delete.retain_artifact is False

    client.delete_sandbox_snapshot("ns-1", "osb-snap-abc", retain_artifact=True)
    assert service.last_snapshot_delete.retain_artifact is True

    digest = "a" * 64
    manifest_ref = f"oci://registry.example.com/snapshots@sha256:{digest}"
    client.delete_snapshot_manifest(
        "ns-1",
        pool_ref="pool-a",
        manifest_ref=manifest_ref,
        snapshot_id="pair-123",
        artifact_digest=digest,
    )
    assert service.last_manifest_delete is not None
    assert service.last_manifest_delete.namespace == "ns-1"
    assert service.last_manifest_delete.pool_ref == "pool-a"
    assert service.last_manifest_delete.manifest_ref == manifest_ref
    assert service.last_manifest_delete.snapshot_id == "pair-123"
    assert service.last_manifest_delete.artifact_digest == digest

    service.manifest_delete_error = (
        grpc.StatusCode.FAILED_PRECONDITION,
        "snapshot manifest is in use: 1 sandbox(es)",
    )
    with pytest.raises(FastPathFailedPrecondition) as exc_info:
        client.delete_snapshot_manifest(
            "ns-1",
            pool_ref="pool-a",
            manifest_ref=manifest_ref,
            snapshot_id="pair-123",
        )
    assert "snapshot manifest is in use" in exc_info.value.message


def test_snapshot_not_found_is_typed(client_and_server):
    client, service = client_and_server
    service.snapshot_get_error = grpc.StatusCode.NOT_FOUND

    with pytest.raises(FastPathNotFound):
        client.get_sandbox_snapshot("ns-1", "osb-snap-missing")


def test_snapshot_and_pause_use_checkpoint_deadline(client_and_server):
    client, service = client_and_server
    req = pb2.CreateSandboxSnapshotRequest(
        request_id="osb-snap-deadline", sandbox=namespaced_reference("ns-1", "fsb-sbx-1")
    )
    client.create_sandbox_snapshot(req)
    paused = client.pause_sandbox("ns-1", "fsb-sbx-1")

    assert 100 < (service.snapshot_create_time_remaining or 0) <= 125
    assert 100 < (service.pause_time_remaining or 0) <= 125
    assert service.last_pause is not None
    assert service.last_pause.optimize is False
    assert paused.sandbox.runtime.state == pb2.RUNTIME_STATE_PUBLISHING
    assert paused.sandbox.checkpoint.publish_state == pb2.CHECKPOINT_PUBLISH_STATE_PUBLISHING

    client.create_sandbox_snapshot(req, timeout_seconds=75.0)
    client.pause_sandbox("ns-1", "fsb-sbx-1", optimize=True, timeout_seconds=65.0)
    assert 60 < (service.snapshot_create_time_remaining or 0) <= 78
    assert 50 < (service.pause_time_remaining or 0) <= 68
    assert service.last_pause.optimize is True


@pytest.mark.parametrize(
    "code,details,expected",
    [
        (grpc.StatusCode.UNAVAILABLE, "required Fastlet fastlet-a is not ready or is draining", True),
        (grpc.StatusCode.UNAVAILABLE, "required affinity Fastlet fastlet-a rejected (AffinityFastletNotReady)", True),
        (grpc.StatusCode.UNAVAILABLE, "assigned Fastlet is unavailable", True),
        (grpc.StatusCode.UNAVAILABLE, "failed to connect to all addresses; last error: UNKNOWN: ipv4:10.0.0.5:9090: Connection refused", False),
        (grpc.StatusCode.UNAVAILABLE, "failed to connect to all addresses; last error: UNKNOWN: ipv4:10.0.0.5:9090: Tls handshake failed (TSI_PROTOCOL_FAILURE): SSL_ERROR_SSL", False),
        (grpc.StatusCode.UNAVAILABLE, "required Fastlet fastlet-a rejected: ipv4:10.0.0.5:9090 connection refused", False),
        (grpc.StatusCode.DEADLINE_EXCEEDED, "Deadline Exceeded", False),
        (grpc.StatusCode.UNAUTHENTICATED, "invalid bearer token", False),
    ],
)
def test_unavailable_expose_message_allowlist(code, details, expected):
    err = fastpath_client._to_fastpath_error(_ScriptedRpcError(code, details))
    assert isinstance(err, FastPathUnavailable)
    assert err.expose_message is expected


def test_error_mapping_covers_common_codes():
    cases = [
        (grpc.StatusCode.NOT_FOUND, FastPathNotFound),
        (grpc.StatusCode.INVALID_ARGUMENT, FastPathInvalidArgument),
        (grpc.StatusCode.RESOURCE_EXHAUSTED, FastPathResourceExhausted),
        (grpc.StatusCode.ALREADY_EXISTS, FastPathConflict),
        (grpc.StatusCode.ABORTED, FastPathConflict),
        (grpc.StatusCode.UNAVAILABLE, FastPathUnavailable),
        (grpc.StatusCode.DEADLINE_EXCEEDED, FastPathUnavailable),
        (grpc.StatusCode.CANCELLED, FastPathUnavailable),
        (grpc.StatusCode.PERMISSION_DENIED, FastPathError),
    ]
    for code, expected in cases:
        error = fastpath_client._to_fastpath_error(_ScriptedRpcError(code))
        assert isinstance(error, expected)
        assert error.code == code.name


def test_resolve_endpoint_matches_shared_wire_fixture():
    fixture_path = (
        Path(__file__).resolve().parents[2]
        / "components/ingress/pkg/fastpath/v2/testdata/resolve_endpoint.json"
    )
    fixture = json.loads(fixture_path.read_text())
    request = pb2.ResolveEndpointRequest(
        sandbox=namespaced_reference("tenant-a", "sandbox-123"),
        target=port_target(44772),
        access_mode=pb2.DIRECT_FASTLET_PROXY,
    )
    response = pb2.ResolveEndpointResponse(
        sandbox_uid="uid-123",
        endpoint=pb2.ResolvedEndpoint(protocol="HTTP", port=44772),
        proxy_endpoint="http://fastlet:5780/v1/sandboxes/uid-123/ports/44772",
        required_headers={"X-Fast-Sandbox-Route-Credential": "issued-credential"},
        route_generation=7,
        expires_at_unix_seconds=2000000060,
    )
    assert request.SerializeToString(deterministic=True).hex() == fixture["request_hex"]
    assert response.SerializeToString(deterministic=True).hex() == fixture["response_hex"]


def test_concurrent_first_use_waits_for_stub_publication(monkeypatch):
    channel = object()
    stub_started = Event()
    release_stub = Event()
    errors: list[Exception] = []

    monkeypatch.setattr(grpc, "secure_channel", lambda *args, **kwargs: channel)
    monkeypatch.setattr(grpc, "intercept_channel", lambda value, interceptor: value)

    def build_stub(_channel):
        stub_started.set()
        assert release_stub.wait(timeout=5)
        return object()

    monkeypatch.setattr(fastpath_client.fastpath_pb2_grpc, "FastPathServiceStub", build_stub)
    client = FastPathClient(token_source=SimpleNamespace(token=lambda: "test-caller"))

    first = Thread(target=client.connect)
    second = Thread(target=lambda: _capture_stub_error(client, errors))
    first.start()
    assert stub_started.wait(timeout=5)
    second.start()
    release_stub.set()
    first.join(timeout=5)
    second.join(timeout=5)

    assert not first.is_alive()
    assert not second.is_alive()
    assert errors == []


def _capture_stub_error(client: FastPathClient, errors: list[Exception]) -> None:
    try:
        client._require_stub()
    except Exception as exc:  # noqa: BLE001 - the assertion needs the exact failure
        errors.append(exc)


class _ScriptedRpcError(grpc.RpcError):
    def __init__(self, code: grpc.StatusCode, details: str | None = None):
        self._code = code
        self._details = details

    def code(self) -> grpc.StatusCode:
        return self._code

    def details(self) -> str:
        return self._details if self._details is not None else f"scripted {self._code.name}"


def test_async_create_get_and_cross_loop_reuse(client_and_server):
    client, service = client_and_server

    async def run_once(name: str):
        req = pb2.CreateSandboxRequest(
            request_id=name,
            namespace="ns-1",
            image="python:3.11",
            pool_ref="default-pool",
            completion=pb2.CREATE_COMPLETION_READY,
        )
        created = await client.create_sandbox_async(req, wait_timeout_millis=45000)
        fetched = await client.get_sandbox_async(
            "ns-1", name, expected_uid=f"uid-{name}", expected_generation=3
        )
        await client.aclose()
        return created, fetched

    # Two distinct event loops sharing the same FastPathClient must not raise cross-loop errors.
    created1, fetched1 = asyncio.run(run_once("sbx-aio-1"))
    created2, fetched2 = asyncio.run(run_once("sbx-aio-2"))

    assert created1.sandbox.identity.name == "sbx-aio-1"
    assert fetched1.generation == 3
    assert created2.sandbox.identity.name == "sbx-aio-2"
    assert fetched2.generation == 3
    assert [r.request_id for r in service.created] == ["sbx-aio-1", "sbx-aio-2"]

    service.get_error = grpc.StatusCode.NOT_FOUND

    async def expect_not_found():
        try:
            with pytest.raises(FastPathNotFound):
                await client.get_sandbox_async("ns-1", "missing")
        finally:
            await client.aclose()

    asyncio.run(expect_not_found())


def test_async_ca_bundle_change_replaces_channel(client_and_server, tmp_path, fastpath_tls):
    client, _ = client_and_server
    ca, _ = fastpath_tls
    bundle = tmp_path / "ca-aio.pem"
    bundle.write_bytes(ca.read_bytes())
    client._tls_ca_file = str(bundle)

    async def run():
        try:
            await client.get_sandbox_async("ns-1", "sbx-1")
            state = client._get_aio_state(create=False)
            assert state is not None
            first_channel = state.channel
            assert first_channel is not None
            await client.get_sandbox_async("ns-1", "sbx-1")
            assert state.channel is first_channel
            bundle.write_bytes(ca.read_bytes() + b"\n")
            await client.get_sandbox_async("ns-1", "sbx-1")
            assert state.channel is not first_channel
            bundle.write_bytes(b"invalid PEM")
            with pytest.raises(FastPathUnavailable, match="CA bundle"):
                await client.get_sandbox_async("ns-1", "sbx-1")
        finally:
            await client.aclose()

    asyncio.run(run())


@pytest.mark.parametrize("invalid_trust", ["wrong-name", "untrusted-ca", "invalid-pem"])
def test_async_tls_rejects_invalid_trust(client_and_server, tmp_path, invalid_trust):
    client, service = client_and_server
    if invalid_trust == "wrong-name":
        client._tls_server_name = "wrong-host.invalid"
    elif invalid_trust == "untrusted-ca":
        client._tls_ca_file = None
    else:
        bad_ca = tmp_path / "bad-ca.pem"
        bad_ca.write_bytes(b"not a pem")
        client._tls_ca_file = str(bad_ca)
    client._timeout_seconds = 1

    async def run():
        try:
            with pytest.raises(FastPathUnavailable):
                await client.get_sandbox_async("ns-1", "sbx-1")
        finally:
            await client.aclose()

    asyncio.run(run())
    assert service.last_get is None


def test_async_ca_rotation_keeps_old_channel_open_until_inflight_call_finishes(
    tmp_path, monkeypatch, fastpath_tls
):
    ca, _ = fastpath_tls
    ca_file = tmp_path / "ca-aio-drain.pem"
    ca_file.write_bytes(ca.read_bytes())
    source = SimpleNamespace(atoken=AsyncMock(return_value="caller-token"))

    channels: list[Mock] = []
    rpc_entered = asyncio.Event()
    release_rpc = asyncio.Event()

    def make_secure_channel(endpoint, creds, options=None, interceptors=None):
        ch = Mock(name=f"aio-channel-{len(channels)}")
        ch.close = AsyncMock()
        channels.append(ch)
        return ch

    monkeypatch.setattr("grpc.aio.secure_channel", make_secure_channel)

    class FakeStub:
        def __init__(self, channel):
            self.channel = channel

        async def GetPool(self, request, timeout=None):
            if self.channel is channels[0]:
                rpc_entered.set()
                await release_rpc.wait()
            return SimpleNamespace(name=request.pool_name)

    monkeypatch.setattr(
        "opensandbox_server.services.fast_sandbox.fastpath_client.fastpath_pb2_grpc.FastPathServiceStub",
        FakeStub,
    )

    client = FastPathClient(
        endpoint="127.0.0.1:9090",
        auth_enabled=True,
        token_source=source,  # type: ignore[arg-type]
        tls_ca_file=str(ca_file),
    )

    async def run():
        inflight = asyncio.create_task(client.get_pool_async("tenant-a", "pool-1"))
        await asyncio.wait_for(rpc_entered.wait(), timeout=2.0)

        # Rotate CA while the first async RPC is still in-flight on channels[0].
        ca_file.write_bytes(ca.read_bytes() + b"\n")
        await client.get_pool_async("tenant-a", "pool-2")
        assert len(channels) == 2
        channels[0].close.assert_not_awaited()

        release_rpc.set()
        await inflight
        channels[0].close.assert_awaited_once()
        await client.aclose()
        channels[1].close.assert_awaited_once()

    asyncio.run(run())


def test_async_multi_loop_concurrent_isolation(client_and_server):
    client, _ = client_and_server
    barrier = Barrier(2)
    observed: list[object] = []
    errors: list[Exception] = []

    def worker(name: str):
        async def run():
            try:
                await client.get_sandbox_async("ns-1", name)
                state = client._get_aio_state(create=False)
                assert state is not None and state.channel is not None
                ch = state.channel
                await asyncio.to_thread(barrier.wait, 5.0)
                # After the peer thread also connected on its own loop, our state must stay intact.
                assert client._get_aio_state(create=False) is state
                assert state.channel is ch
                observed.append(ch)
                await client.get_sandbox_async("ns-1", name)
            finally:
                await client.aclose()

        try:
            asyncio.run(run())
        except Exception as exc:  # noqa: BLE001
            errors.append(exc)

    t1 = Thread(target=worker, args=("sbx-t1",))
    t2 = Thread(target=worker, args=("sbx-t2",))
    t1.start()
    t2.start()
    t1.join(timeout=10)
    t2.join(timeout=10)

    assert errors == []
    assert len(observed) == 2
    assert observed[0] is not observed[1]


def test_aclose_waits_for_inflight_aconnect_and_closes_channel(monkeypatch):
    atoken_entered = asyncio.Event()
    release_atoken = asyncio.Event()
    created_channels: list[Mock] = []

    class _SlowTokenSource:
        async def atoken(self) -> str:
            atoken_entered.set()
            await release_atoken.wait()
            return "tok"

    def make_secure_channel(endpoint, creds, options=None, interceptors=None):
        ch = Mock(name="aio-channel")
        ch.close = AsyncMock()
        created_channels.append(ch)
        return ch

    monkeypatch.setattr("grpc.aio.secure_channel", make_secure_channel)
    monkeypatch.setattr(
        "opensandbox_server.services.fast_sandbox.fastpath_client.fastpath_pb2_grpc.FastPathServiceStub",
        lambda ch: SimpleNamespace(channel=ch),
    )

    client = FastPathClient(
        endpoint="127.0.0.1:9090",
        auth_enabled=True,
        token_source=_SlowTokenSource(),  # type: ignore[arg-type]
    )

    async def run():
        connect_task = asyncio.create_task(client.aconnect())
        await asyncio.wait_for(atoken_entered.wait(), timeout=2.0)

        close_task = asyncio.create_task(client.aclose())
        await asyncio.sleep(0)
        assert not close_task.done()

        release_atoken.set()
        await asyncio.gather(connect_task, close_task)

        assert len(created_channels) == 1
        created_channels[0].close.assert_awaited_once()
        state = client._get_aio_state(create=False)
        assert state is not None
        assert state.channel is None

    asyncio.run(run())


def test_async_create_concurrency_bypasses_thread_pool_cap():
    """96 concurrent FastSandboxService.create_sandbox calls must run concurrently
    on the event loop rather than serializing in 32-thread waves."""
    from opensandbox_server.api.schema import CreateSandboxRequest, ImageSpec, ResourceLimits
    from opensandbox_server.config import AppConfig, KubernetesRuntimeConfig, RuntimeConfig
    from opensandbox_server.services.fast_sandbox.cr_reader import PoolSnapshot
    from opensandbox_server.services.fast_sandbox.service import FastSandboxService

    class _DelayedAsyncFastPath:
        def __init__(self):
            self.in_flight = 0
            self.max_in_flight = 0

        async def create_sandbox_async(self, request, *, wait_timeout_millis=None):
            self.in_flight += 1
            self.max_in_flight = max(self.max_in_flight, self.in_flight)
            try:
                await asyncio.sleep(0.08)
            finally:
                self.in_flight -= 1
            return pb2.CreateSandboxResponse(
                sandbox=_sandbox(request.request_id),
                generation=1,
                completion=request.completion,
            )

        def close(self):
            pass

    fastpath = _DelayedAsyncFastPath()
    config = AppConfig(
        runtime=RuntimeConfig(type="kubernetes", execd_image="opensandbox/execd:test"),
        kubernetes=KubernetesRuntimeConfig(
            namespace="ns-1",
            fastpath_resource_pool="default-pool",
        ),
    )
    service = FastSandboxService(config, fastpath_client=fastpath)  # type: ignore[arg-type]
    pool_snap = PoolSnapshot(
        name="default-pool",
        namespace="ns-1",
        is_resource_aware=True,
        resources={"cpu": "500m", "memory": "512Mi"},
        action_handlers=(),
    )
    service._pool_reader = SimpleNamespace(get=lambda ns, name: pool_snap)  # type: ignore[assignment]

    async def run_burst():
        req = CreateSandboxRequest(
            image=ImageSpec(uri="python:3.11"),
            entrypoint=["sleep", "60"],
            timeout=60,
            resourceLimits=ResourceLimits({"cpu": "500m", "memory": "512Mi"}),
        )
        return await asyncio.gather(*(service.create_sandbox(req) for _ in range(96)))

    results = asyncio.run(run_burst())
    assert len(results) == 96
    assert fastpath.max_in_flight == 96


def test_async_create_recovery_via_get_sandbox_async_and_403_pool_fallback():
    from kubernetes.client import ApiException

    from opensandbox_server.api.schema import CreateSandboxRequest, ImageSpec, ResourceLimits
    from opensandbox_server.config import AppConfig, KubernetesRuntimeConfig, RuntimeConfig
    from opensandbox_server.services.fast_sandbox.service import FastSandboxService

    class _FallbackAsyncFastPath:
        def __init__(self):
            self.get_pool_async_calls: list[tuple[str, str]] = []
            self.get_sandbox_async_calls: list[tuple[str, str]] = []

        async def get_pool_async(self, namespace: str, pool_name: str):
            self.get_pool_async_calls.append((namespace, pool_name))
            return pb2.PoolInfo(
                namespace=namespace,
                name=pool_name,
                sandbox_cpu="500m",
                sandbox_memory="512Mi",
                sandbox_resource_profile=pb2.SandboxResourceProfileInfo(
                    mode=pb2.SANDBOX_RESOURCE_MODE_RESOURCE_AWARE,
                ),
            )

        async def create_sandbox_async(self, request, *, wait_timeout_millis=None):
            raise FastPathUnavailable("DEADLINE_EXCEEDED", "rpc timed out after intent persisted")

        async def get_sandbox_async(self, namespace: str, sandbox_name: str):
            self.get_sandbox_async_calls.append((namespace, sandbox_name))
            return pb2.GetSandboxResponse(sandbox=_sandbox(sandbox_name), generation=1)

        def close(self):
            pass

    fastpath = _FallbackAsyncFastPath()
    config = AppConfig(
        runtime=RuntimeConfig(type="kubernetes", execd_image="opensandbox/execd:test"),
        kubernetes=KubernetesRuntimeConfig(
            namespace="ns-1",
            fastpath_resource_pool="default-pool",
        ),
    )
    service = FastSandboxService(config, fastpath_client=fastpath)  # type: ignore[arg-type]

    def forbidden_pool(ns: str, name: str):
        raise ApiException(status=403, reason="Forbidden")

    service._pool_reader = SimpleNamespace(
        get_cached=lambda ns, name: None,
        get=forbidden_pool,
    )  # type: ignore[assignment]

    req = CreateSandboxRequest(
        image=ImageSpec(uri="python:3.11"),
        entrypoint=["sleep", "60"],
        timeout=60,
        resourceLimits=ResourceLimits({"cpu": "500m", "memory": "512Mi"}),
    )
    response = asyncio.run(service.create_sandbox(req))

    assert response.id.startswith("fsb-")
    assert fastpath.get_pool_async_calls == [("ns-1", "default-pool")]
    assert fastpath.get_sandbox_async_calls == [("ns-1", response.id)]


def test_template_mode_create_runs_resolve_template_service_off_event_loop():
    import threading

    from opensandbox_server.api.schema import CreateSandboxRequest
    from opensandbox_server.config import AppConfig, KubernetesRuntimeConfig, RuntimeConfig
    from opensandbox_server.services.fast_sandbox.cr_reader import PoolSnapshot
    from opensandbox_server.services.fast_sandbox.service import FastSandboxService

    class _TemplateAsyncFastPath:
        async def create_sandbox_async(self, request, *, wait_timeout_millis=None):
            return pb2.CreateSandboxResponse(
                sandbox=_sandbox(request.request_id),
                generation=1,
                completion=request.completion,
            )

        def close(self):
            pass

    config = AppConfig(
        runtime=RuntimeConfig(type="kubernetes", execd_image="opensandbox/execd:test"),
        kubernetes=KubernetesRuntimeConfig(
            namespace="ns-1",
            fastpath_resource_pool="default-pool",
        ),
    )
    service = FastSandboxService(config, fastpath_client=_TemplateAsyncFastPath())  # type: ignore[arg-type]
    pool_snap = PoolSnapshot(
        name="default-pool",
        namespace="ns-1",
        is_resource_aware=True,
        resources={"cpu": "500m", "memory": "512Mi"},
        action_handlers=("runtime-init",),
    )
    service._pool_reader = SimpleNamespace(
        get_cached=lambda ns, name: pool_snap,
        get=lambda ns, name: pool_snap,
    )  # type: ignore[assignment]

    resolve_threads: list[int] = []

    class _FakeTemplateService:
        def resolve_template_artifact(self, template_id: str):
            return (
                "registry.example.com/tpl:1",
                ["sleep", "60"],
                {"cpu": "500m", "memory": "512Mi"},
            )

    def fake_resolve_template_service():
        resolve_threads.append(threading.get_ident())
        return _FakeTemplateService()

    service.resolve_template_service = fake_resolve_template_service  # type: ignore[method-assign]

    async def run():
        loop_thread = threading.get_ident()
        req = CreateSandboxRequest.model_construct(template_id="tpl-1", timeout=60)
        resp = await service.create_sandbox(req)
        return loop_thread, resp

    loop_thread, resp = asyncio.run(run())
    assert resp.id.startswith("fsb-")
    assert len(resolve_threads) == 1
    assert resolve_threads[0] != loop_thread


def test_delete_sandbox_async_sends_namespaced_reference(client_and_server):
    client, service = client_and_server

    async def run():
        try:
            await client.delete_sandbox_async("ns-1", "fsb-del-1", expected_uid="uid-123")
        finally:
            await client.aclose()

    asyncio.run(run())
    assert service.last_delete is not None
    assert service.last_delete.sandbox.namespaced_name.name == "fsb-del-1"
    assert service.last_delete.sandbox.expected_uid == "uid-123"


@pytest.mark.parametrize("cancellation_mode", ["asyncio", "anyio"])
@pytest.mark.parametrize("stage", ["create_rpc", "get_recovery", "idle_annotation", "conflict"])
def test_fsb_create_cancellation_rollback_and_rejection_guard(cancellation_mode: str, stage: str):
    import anyio
    from fastapi import HTTPException

    from opensandbox_server.api.schema import (
        CreateSandboxRequest,
        IdlePolicy,
        ImageSpec,
        ResourceLimits,
        SandboxLifecycle,
    )
    from opensandbox_server.config import AppConfig, KubernetesRuntimeConfig, RuntimeConfig
    from opensandbox_server.services.fast_sandbox.cr_reader import PoolSnapshot
    from opensandbox_server.services.fast_sandbox.service import FastSandboxService

    release_sync = Event()
    deleted: list[tuple[str, str]] = []
    created_ids: list[str] = []
    entered_holder: list[asyncio.Event] = []
    loop_holder: list[asyncio.AbstractEventLoop] = []

    class _CancelFastPath:
        async def create_sandbox_async(self, request, *, wait_timeout_millis=None):
            if stage == "conflict":
                raise FastPathConflict("ALREADY_EXISTS", "existing")
            created_ids.append(request.request_id)
            if stage == "create_rpc":
                entered_holder[0].set()
                await asyncio.Future()
            if stage == "get_recovery":
                raise FastPathUnavailable("DEADLINE_EXCEEDED", "rpc timed out")
            return pb2.CreateSandboxResponse(sandbox=_sandbox(request.request_id), generation=1)

        async def get_sandbox_async(self, namespace: str, sandbox_name: str):
            entered_holder[0].set()
            await asyncio.Future()

        async def delete_sandbox_async(self, namespace: str, sandbox_name: str, *, expected_uid: str = ""):
            await asyncio.sleep(0)
            deleted.append((namespace, sandbox_name))
            raise FastPathNotFound("NOT_FOUND", "already absent")

        def close(self):
            pass

    config = AppConfig(
        runtime=RuntimeConfig(type="kubernetes", execd_image="opensandbox/execd:test"),
        kubernetes=KubernetesRuntimeConfig(namespace="ns-1", fastpath_resource_pool="default-pool"),
    )
    service = FastSandboxService(config, fastpath_client=_CancelFastPath())  # type: ignore[arg-type]
    pool_snap = PoolSnapshot("default-pool", "ns-1", True, {"cpu": "500m", "memory": "512Mi"}, ())
    service._pool_reader = SimpleNamespace(get_cached=lambda ns, name: pool_snap)  # type: ignore[assignment]
    tracked_deletes: list[tuple[str, str]] = []
    tracked_writes: list[tuple[str, str, str | None]] = []
    service._cr_reader = SimpleNamespace(
        invalidate=lambda ns: None,
        track_write=lambda ns, resp: None,
        track_delete=lambda ns, sid, resp=None: tracked_deletes.append((ns, sid)),
        track_external_write=lambda ns, sid, *, expected_uid=None, confirm=None, preserves_immutable=False: tracked_writes.append(
            (ns, sid, expected_uid)
        ),
        close=lambda: None,
    )  # type: ignore[assignment]
    recorded: list[str] = []
    service._record_activity = recorded.append  # type: ignore[method-assign]
    if stage == "idle_annotation":
        service._persist_idle_policy_annotation = lambda *_: (  # type: ignore[method-assign]
            loop_holder[0].call_soon_threadsafe(entered_holder[0].set),
            release_sync.wait(timeout=5),
        )

    req = CreateSandboxRequest(
        image=ImageSpec(uri="python:3.11"),
        entrypoint=["sleep", "60"],
        timeout=60,
        resourceLimits=ResourceLimits({"cpu": "500m", "memory": "512Mi"}),
        lifecycle=SandboxLifecycle(idlePolicy=IdlePolicy(idleTimeoutSeconds=300, onIdle="pause"))
        if stage == "idle_annotation"
        else None,
    )
    if stage == "conflict":
        with pytest.raises(HTTPException) as exc_info:
            asyncio.run(service.create_sandbox(req))
        assert exc_info.value.status_code == 409 and deleted == []
        return

    async def run():
        entered = asyncio.Event()
        entered_holder.append(entered)
        loop_holder.append(asyncio.get_running_loop())
        try:
            if cancellation_mode == "anyio":
                async with anyio.create_task_group() as group:
                    group.start_soon(service.create_sandbox, req)
                    await asyncio.wait_for(entered.wait(), timeout=5)
                    group.cancel_scope.cancel()
                    with anyio.CancelScope(shield=True):
                        await asyncio.sleep(0)
                        release_sync.set()
            else:
                task = asyncio.create_task(service.create_sandbox(req))
                await asyncio.wait_for(entered.wait(), timeout=5)
                task.cancel()
                await asyncio.sleep(0)
                release_sync.set()
                with pytest.raises(asyncio.CancelledError):
                    await asyncio.wait_for(task, timeout=5)
        finally:
            release_sync.set()

    asyncio.run(run())
    assert deleted == [("ns-1", created_ids[0])]
    if stage == "idle_annotation":
        assert tracked_writes == [("ns-1", created_ids[0], f"uid-{created_ids[0]}")]
    assert ("ns-1", created_ids[0]) in tracked_deletes and recorded == []
