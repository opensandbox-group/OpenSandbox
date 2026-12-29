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

"""Public warm admission exercised through real routes, service and K8s adapter."""

from copy import deepcopy
from types import SimpleNamespace
from uuid import uuid4

import pytest
from kubernetes.client import ApiException, V1Node, V1ObjectMeta, V1NodeStatus, V1NodeCondition

from opensandbox_server.api import lifecycle
from opensandbox_server.repositories.snapshots.sqlite import SQLiteSnapshotRepository
from opensandbox_server.services.k8s.snapshot_runtime import (
    KubernetesSnapshotRuntime,
    build_public_snapshot_name,
)
from opensandbox_server.services.snapshot_models import (
    SnapshotRecord,
    SnapshotState,
    SnapshotStatusRecord,
    SnapshotType,
)
from opensandbox_server.services.snapshot_service import PersistedSnapshotService
from tests.snapshot_fixtures import vm_restore_config, vm_snapshot_cr

SID = "11111111-2222-4333-8444-555555555555"
UID_PIN = "sandbox.opensandbox.io/warm-snapshot-uid"
GEN_PIN = "sandbox.opensandbox.io/warm-snapshot-generation"


class WarmAPICluster:
    def __init__(self, record):
        self.source = vm_snapshot_cr(record)
        self.source["metadata"].update(name=build_public_snapshot_name(SID), namespace="default")
        self.source["metadata"]["labels"]["opensandbox.io/snapshot-scope"] = "public"
        self.source["status"].update(
            sourceNodeName="node-221", restoreManifestDigest="sha256:" + "a" * 64
        )
        self.mappings = {}
        self.nodes = {
            name: V1Node(
                metadata=V1ObjectMeta(
                    name=name,
                    labels={"opensandbox.io/runtime": "kata-firecracker", "zone": "local"},
                ),
                status=V1NodeStatus(conditions=[V1NodeCondition(type="Ready", status="True")]),
            )
            for name in ["node-221", "node-219"]
        }
        self.writes = []
        self.fail_list = False
        self.before_create = None

    def get_custom_object(self, *, plural, name, fresh=False, **kwargs):
        assert fresh, "admission read used informer cache"
        return deepcopy(self.source if plural == "sandboxsnapshots" else self.mappings.get(name))

    def create_custom_object(self, *, plural, body, **kwargs):
        assert plural == "warmmappings"
        if self.before_create:
            self.before_create()
        name = body["metadata"]["name"]
        if name in self.mappings:
            raise ApiException(status=409)
        item = deepcopy(body)
        item["metadata"].update(uid=str(uuid4()), resourceVersion="1", generation=1)
        self.mappings[name] = item
        self.writes.append(("create", deepcopy(item)))
        return deepcopy(item)

    def get_core_v1_api(self):
        return self

    def get_custom_objects_api(self):
        return self

    def read_node(self, name, **kwargs):
        if name not in self.nodes:
            raise ApiException(status=404)
        return self.nodes[name]

    def list_node(self, label_selector="", **kwargs):
        terms = [term.split("=", 1) for term in label_selector.split(",") if term]
        return SimpleNamespace(
            items=[
                node
                for node in self.nodes.values()
                if all(node.metadata.labels.get(k) == v for k, v in terms)
            ]
        )

    def list_namespaced_custom_object(self, **kwargs):
        if self.fail_list:
            raise ApiException(status=403, reason="private upstream details")
        return {"items": deepcopy(list(self.mappings.values()))}

    def delete_custom_object(self, *, name, preconditions=None, **kwargs):
        item = self.mappings[name]
        assert preconditions["uid"] == item["metadata"]["uid"]
        assert preconditions["resourceVersion"] == item["metadata"]["resourceVersion"]
        self.writes.append(("delete", name))
        item["metadata"]["deletionTimestamp"] = "2026-11-19T00:00:00Z"


@pytest.fixture
def warm_api(tmp_path, monkeypatch):
    repo = SQLiteSnapshotRepository(tmp_path / "warm.db")
    record = SnapshotRecord(
        id=SID,
        source_sandbox_id="source-001",
        snapshot_type=SnapshotType.VM_SNAPSHOT,
        restore_config=vm_restore_config(),
        status=SnapshotStatusRecord(state=SnapshotState.READY),
    )
    record = repo.create(record)
    cluster = WarmAPICluster(record)
    runtime = KubernetesSnapshotRuntime(cluster, namespace="default", enable_vm_snapshot=True)
    service = PersistedSnapshotService(
        repo, SimpleNamespace(), runtime, recover_unfinished_snapshots=False
    )
    monkeypatch.setattr(lifecycle, "snapshot_service", service)
    yield cluster, repo, record, runtime
    service.close()


def test_warm_post_accepts_and_get_projects_pending(client, auth_headers, warm_api):
    cluster, _, _, _ = warm_api
    response = client.post(
        f"/v1/snapshots/{SID}/warm", json={"targetNodes": ["node-221"]}, headers=auth_headers
    )
    assert response.status_code == 202, response.text
    mapping = next(iter(cluster.mappings.values()))
    assert mapping["spec"] == {
        "snapshotName": "osb-snap-11111111222243338444555555555555",
        "nodeName": "node-221",
    }
    assert mapping["metadata"]["annotations"][UID_PIN] == "synthetic-cr-uid"
    assert mapping["metadata"]["annotations"][GEN_PIN] == "1"
    assert "sandbox.opensandbox.io/warm-consumer" in mapping["metadata"]["finalizers"]
    response = client.get(f"/v1/snapshots/{SID}/warm", headers=auth_headers)
    assert response.status_code == 200, response.text
    assert response.json() == {
        "mappings": [
            {"nodeName": "node-221", "state": "Pending", "sizeBytes": 0, "cleanupPending": False}
        ]
    }


def test_warm_accepts_targets_across_pool_nodes(client, auth_headers, warm_api):
    cluster, *_ = warm_api
    response = client.post(
        f"/v1/snapshots/{SID}/warm",
        json={"targetNodes": ["node-221", "node-219"]},
        headers=auth_headers,
    )
    assert response.status_code == 202, response.text
    assert {item["spec"]["nodeName"] for item in cluster.mappings.values()} == {
        "node-221",
        "node-219",
    }
    assert all(
        item["spec"]["snapshotName"] == "osb-snap-11111111222243338444555555555555"
        for item in cluster.mappings.values()
    )


def test_warm_selector_accepts_non_source_pool_nodes(client, auth_headers, warm_api):
    cluster, *_ = warm_api
    response = client.post(
        f"/v1/snapshots/{SID}/warm",
        json={"nodeSelector": {"zone": "local"}},
        headers=auth_headers,
    )
    assert response.status_code == 202, response.text
    assert {item["spec"]["nodeName"] for item in cluster.mappings.values()} == {
        "node-221",
        "node-219",
    }


@pytest.mark.parametrize("method", ["get", "post"])
def test_warm_requires_authentication(client, warm_api, method):
    cluster, *_ = warm_api
    response = getattr(client, method)(f"/v1/snapshots/{SID}/warm")
    assert response.status_code == 401
    assert cluster.writes == []


@pytest.mark.parametrize(
    "body",
    [
        {"targetNodes": ["node-221", "missing"]},
        {"nodeSelector": {"zone": "unknown"}},
    ],
)
def test_warm_validates_all_targets_before_writes(client, auth_headers, warm_api, body):
    cluster, *_ = warm_api
    response = client.post(f"/v1/snapshots/{SID}/warm", json=body, headers=auth_headers)
    assert response.status_code == 400, response.text
    assert cluster.writes == []


@pytest.mark.parametrize(
    "body",
    [
        {"targetNodes": []},
        {"targetNodes": ["node-221", "node-221"]},
        {"targetNodes": ["node-221"], "nodeSelector": {"zone": "local"}},
        {"nodeSelector": {}},
        {"nodeSelector": {"zone=bad": "local"}},
        {"targetNodes": ["node-221"], "snapshotName": "foreign"},
    ],
)
def test_warm_rejects_malformed_selection(client, auth_headers, warm_api, body):
    cluster, *_ = warm_api
    response = client.post(f"/v1/snapshots/{SID}/warm", json=body, headers=auth_headers)
    assert response.status_code == 422, response.text
    assert cluster.writes == []


@pytest.mark.parametrize(
    "mode",
    [
        "pool",
        "notready",
        "deleting-node",
        "deleting-source",
        "source-generation",
        "source-uid",
        "public-owner",
        "source-notready",
        "rootfs",
    ],
)
def test_warm_rejects_invalid_source_or_node(client, auth_headers, warm_api, mode):
    cluster, _, _, _ = warm_api
    expected = 409
    if mode == "pool":
        cluster.nodes["node-221"].metadata.labels = {}
        expected = 400
    elif mode == "notready":
        cluster.nodes["node-221"].status.conditions[0].status = "False"
        expected = 400
    elif mode == "deleting-node":
        cluster.nodes["node-221"].metadata.deletion_timestamp = "now"
        expected = 400
    elif mode == "deleting-source":
        cluster.source["metadata"]["deletionTimestamp"] = "now"
    elif mode == "source-generation":
        cluster.source["metadata"]["generation"] = 2
    elif mode == "source-uid":
        cluster.source["metadata"]["uid"] = "replacement"
    elif mode == "public-owner":
        cluster.source["metadata"]["labels"]["opensandbox.io/snapshot-id"] = "other"
    elif mode == "source-notready":
        cluster.source["status"]["phase"] = "Committing"
    elif mode == "rootfs":
        cluster.source["spec"]["policy"]["type"] = "Rootfs"
    response = client.post(
        f"/v1/snapshots/{SID}/warm", json={"targetNodes": ["node-221"]}, headers=auth_headers
    )
    assert response.status_code == expected, response.text
    assert cluster.writes == []


@pytest.mark.parametrize("method", ["get", "post"])
def test_warm_missing_public_record_cannot_use_cr_name(client, auth_headers, warm_api, method):
    cluster, *_ = warm_api
    response = getattr(client, method)(
        "/v1/snapshots/osb-snap-11111111222243338444555555555555/warm", headers=auth_headers
    )
    assert response.status_code == 404, response.text
    assert cluster.writes == []


def test_warm_repeat_post_is_idempotent_and_conflicting_owner_is_preserved(
    client, auth_headers, warm_api
):
    cluster, *_ = warm_api
    url = f"/v1/snapshots/{SID}/warm"
    first = client.post(url, json={"targetNodes": ["node-221"]}, headers=auth_headers)
    assert first.status_code == 202, first.text
    original = deepcopy(next(iter(cluster.mappings.values())))
    second = client.post(url, json={"targetNodes": ["node-221"]}, headers=auth_headers)
    assert second.status_code == 202, second.text
    assert list(cluster.mappings.values()) == [original]
    mapping = next(iter(cluster.mappings.values()))
    mapping["metadata"]["annotations"][UID_PIN] = "foreign"
    response = client.post(url, json={"targetNodes": ["node-221"]}, headers=auth_headers)
    assert response.status_code == 409, response.text
    assert len(cluster.writes) == 1
    assert mapping["metadata"]["annotations"][UID_PIN] == "foreign"


def test_warm_failed_retry_requests_owned_cleanup_before_recreation(client, auth_headers, warm_api):
    cluster, *_ = warm_api
    url = f"/v1/snapshots/{SID}/warm"
    response = client.post(url, json={"targetNodes": ["node-221"]}, headers=auth_headers)
    assert response.status_code == 202, response.text
    mapping = next(iter(cluster.mappings.values()))
    mapping["status"] = {"phase": "Failed", "cleanupPending": True, "errorCode": "WARM_FAILED"}
    response = client.post(url, json={"targetNodes": ["node-221"]}, headers=auth_headers)
    assert response.status_code == 409, response.text
    assert [w[0] for w in cluster.writes] == ["create", "delete"]
    assert mapping["metadata"]["finalizers"] == ["sandbox.opensandbox.io/warm-consumer"]
    assert mapping["status"]["cleanupPending"] is True


def test_warm_get_does_not_report_stale_ready(client, auth_headers, warm_api):
    cluster, *_ = warm_api
    url = f"/v1/snapshots/{SID}/warm"
    assert (
        client.post(url, json={"targetNodes": ["node-221"]}, headers=auth_headers).status_code
        == 202
    )
    mapping = next(iter(cluster.mappings.values()))
    mapping["status"] = {"phase": "Ready", "observedGeneration": 0, "sizeBytes": 123}
    response = client.get(url, headers=auth_headers)
    assert response.status_code == 200, response.text
    assert response.json()["mappings"][0]["state"] != "Ready"


@pytest.mark.parametrize("code", ["WARM_TIMEOUT", "WARM_FAILED", "WARM_OPERATION_UNCERTAIN"])
def test_warm_get_preserves_node_failure_classification(client, auth_headers, warm_api, code):
    cluster, *_ = warm_api
    url = f"/v1/snapshots/{SID}/warm"
    assert client.post(url, json={"targetNodes": ["node-221"]}, headers=auth_headers).status_code == 202
    mapping = next(iter(cluster.mappings.values()))
    message = "Snapshot preparation exceeded its absolute deadline."
    mapping["status"] = {
        "phase": "Failed",
        "cleanupPending": True,
        "errorCode": code,
        "errorMessage": message,
    }
    response = client.get(url, headers=auth_headers)
    assert response.status_code == 200, response.text
    projected = response.json()["mappings"][0]
    assert projected["state"] == "Failed"
    assert projected["errorCode"] == code
    assert projected["errorMessage"] == message
    assert projected["cleanupPending"] is True


def test_warm_get_reports_backend_failure_without_leaking_details(client, auth_headers, warm_api):
    cluster, *_ = warm_api
    cluster.fail_list = True
    response = client.get(f"/v1/snapshots/{SID}/warm", headers=auth_headers)
    assert response.status_code == 503, response.text
    assert "private upstream details" not in response.text


def ready_warm_mapping(cluster):
    mapping = next(iter(cluster.mappings.values()))
    source = cluster.source
    mapping["status"] = {
        "phase": "Ready",
        "observedGeneration": 1,
        "operationGeneration": 1,
        "operationID": "operation-1",
        "agentPodUID": "agent-1",
        "nodeName": "node-221",
        "imageRef": "owned-image",
        "leaseID": "owned-lease",
        "completionTime": "2026-11-19T00:00:00Z",
        "sizeBytes": 1024,
        "binding": {
            "snapshotName": source["metadata"]["name"],
            "snapshotUID": "synthetic-cr-uid",
            "snapshotGeneration": 1,
            "sourceNodeName": "node-221",
            "runtimeClassName": "kata-firecracker",
            "manifestDigest": "sha256:" + "a" * 64,
            "artifactDigest": "sha256:" + "f" * 64,
            "artifactSizeBytes": 1024,
        },
    }
    return mapping


def test_warm_get_projects_current_ready_binding(client, auth_headers, warm_api):
    cluster, *_ = warm_api
    url = f"/v1/snapshots/{SID}/warm"
    assert (
        client.post(url, json={"targetNodes": ["node-221"]}, headers=auth_headers).status_code
        == 202
    )
    ready_warm_mapping(cluster)
    response = client.get(url, headers=auth_headers)
    assert response.status_code == 200, response.text
    assert response.json()["mappings"] == [
        {"nodeName": "node-221", "state": "Ready", "sizeBytes": 1024, "cleanupPending": False}
    ]


@pytest.mark.parametrize(
    "mode",
    [
        "zero-size",
        "missing-agent",
        "cleanup",
        "observed-generation",
        "operation-generation",
        "source-binding",
        "deleting",
    ],
)
def test_warm_ready_requires_complete_current_evidence(client, auth_headers, warm_api, mode):
    cluster, *_ = warm_api
    url = f"/v1/snapshots/{SID}/warm"
    assert (
        client.post(url, json={"targetNodes": ["node-221"]}, headers=auth_headers).status_code
        == 202
    )
    mapping = ready_warm_mapping(cluster)
    if mode == "zero-size":
        mapping["status"]["sizeBytes"] = 0
    elif mode == "missing-agent":
        mapping["status"].pop("agentPodUID")
    elif mode == "cleanup":
        mapping["status"]["cleanupPending"] = True
    elif mode == "observed-generation":
        mapping["status"]["observedGeneration"] = 2
    elif mode == "operation-generation":
        mapping["status"]["operationGeneration"] = 2
    elif mode == "source-binding":
        mapping["status"]["binding"]["snapshotUID"] = "foreign"
    elif mode == "deleting":
        mapping["metadata"]["deletionTimestamp"] = "now"
    response = client.get(url, headers=auth_headers)
    assert response.status_code == 200, response.text
    assert response.json()["mappings"][0]["state"] == "Failed"


def test_warm_failed_mapping_without_consumer_fence_is_not_deleted(client, auth_headers, warm_api):
    cluster, *_ = warm_api
    url = f"/v1/snapshots/{SID}/warm"
    assert (
        client.post(url, json={"targetNodes": ["node-221"]}, headers=auth_headers).status_code
        == 202
    )
    mapping = ready_warm_mapping(cluster)
    mapping["status"]["phase"] = "Failed"
    mapping["metadata"]["finalizers"] = []
    response = client.post(url, json={"targetNodes": ["node-221"]}, headers=auth_headers)
    assert response.status_code == 409, response.text
    assert len(cluster.writes) == 1, "failed mapping without a cleanup fence was deleted"


def test_warm_concurrent_matching_create_adopts_winner(client, auth_headers, warm_api):
    cluster, *_ = warm_api
    original = cluster.create_custom_object

    def race(**kwargs):
        body = deepcopy(kwargs["body"])
        body["metadata"].update(uid="winner-uid", resourceVersion="11", generation=1)
        cluster.mappings[body["metadata"]["name"]] = body
        raise ApiException(status=409)

    cluster.create_custom_object = race
    response = client.post(
        f"/v1/snapshots/{SID}/warm", json={"targetNodes": ["node-221"]}, headers=auth_headers
    )
    assert response.status_code == 202, response.text
    assert next(iter(cluster.mappings.values()))["metadata"]["uid"] == "winner-uid"
    cluster.create_custom_object = original


@pytest.mark.parametrize(
    "mode",
    [
        "disabled",
        "unsupported",
        "deleting-metadata",
        "rootfs-metadata",
        "missing-record",
        "submission-owner",
    ],
)
def test_warm_metadata_and_capability_gates(client, auth_headers, warm_api, mode):
    cluster, repo, record, runtime = warm_api
    expected = 409
    if mode == "disabled":
        runtime._enable_vm_snapshot = False
        expected = 501
    elif mode == "unsupported":
        lifecycle.snapshot_service._snapshot_runtime = SimpleNamespace()
        expected = 501
    elif mode == "deleting-metadata":
        record.status.state = SnapshotState.DELETING
        repo.update(record)
    elif mode == "rootfs-metadata":
        record.snapshot_type = SnapshotType.ROOTFS
        repo.update(record)
    elif mode == "missing-record":
        repo.delete(SID, expected_version=repo.get(SID).metadata_version)
        expected = 404
    elif mode == "submission-owner":
        from datetime import datetime, timezone
        from opensandbox_server.services.snapshot_models import SnapshotSubmission

        record.submission = SnapshotSubmission(
            token="private-submission-token",
            runtime_name=build_public_snapshot_name(SID),
            deadline=datetime.now(timezone.utc),
        )
        repo.update(record)
    response = client.post(
        f"/v1/snapshots/{SID}/warm", json={"targetNodes": ["node-221"]}, headers=auth_headers
    )
    assert response.status_code == expected, response.text
    assert cluster.writes == []
    assert "private-submission-token" not in response.text


@pytest.mark.parametrize(
    "mode",
    [
        "missing-node-status",
        "invalid-manifest",
        "changed-fingerprint",
        "zero-artifact",
        "invalid-artifact-digest",
    ],
)
def test_warm_rejects_incomplete_admission_evidence(client, auth_headers, warm_api, mode):
    cluster, repo, record, _ = warm_api
    expected = 409
    if mode == "missing-node-status":
        cluster.nodes["node-221"].status = None
        expected = 400
    elif mode == "invalid-manifest":
        cluster.source["status"]["restoreManifestDigest"] = "invalid"
    elif mode == "changed-fingerprint":
        cluster.source["status"]["runtimeFingerprint"]["cpuFeatureSet"] = "changed"
    elif mode == "zero-artifact":
        record.restore_config.artifact = type(record.restore_config.artifact)(
            uri=record.restore_config.artifact.uri,
            digest=record.restore_config.artifact.digest,
            size_bytes=0,
        )
        cluster.source["status"]["artifactSizeBytes"] = 0
        repo.update(record)
    elif mode == "invalid-artifact-digest":
        record.restore_config.artifact = type(record.restore_config.artifact)(
            uri=record.restore_config.artifact.uri, digest="invalid", size_bytes=1024
        )
        cluster.source["status"]["archiveSha256"] = "invalid"
        repo.update(record)
    response = client.post(
        f"/v1/snapshots/{SID}/warm", json={"targetNodes": ["node-221"]}, headers=auth_headers
    )
    assert response.status_code == expected, response.text
    assert cluster.writes == []


@pytest.mark.parametrize("body", [None, {}])
def test_warm_requires_an_explicit_target_selection(client, auth_headers, warm_api, body):
    cluster, *_ = warm_api
    kwargs = {} if body is None else {"json": body}
    response = client.post(f"/v1/snapshots/{SID}/warm", headers=auth_headers, **kwargs)
    assert response.status_code == 400, response.text
    assert cluster.writes == []
