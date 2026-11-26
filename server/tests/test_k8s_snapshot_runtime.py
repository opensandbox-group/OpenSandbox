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

from copy import deepcopy
from types import SimpleNamespace
from unittest.mock import Mock

import pytest
from kubernetes.client import ApiException
from urllib3.exceptions import ProtocolError

from opensandbox_server.services.k8s.snapshot_runtime import (
    KubernetesSnapshotRuntime,
    build_public_snapshot_name,
    build_public_snapshot_tag,
)
from opensandbox_server.services.snapshot_models import SnapshotState, SnapshotType
from opensandbox_server.services.snapshot_runtime import SnapshotCreateSpec
from opensandbox_server.services.snapshot_runtime import SnapshotRuntimeUnavailable


SNAPSHOT_ID = "11111111-2222-4333-8444-555555555555"
SNAPSHOT_HEX = "11111111222243338444555555555555"
SANDBOX_ID = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"


class FakeK8sClient:
    def __init__(self, runtime_class=None) -> None:
        self.objects: dict[str, dict] = {}
        self.workloads: dict[str, dict] = {}
        self.pods: dict[str, dict] = {}
        self.runtime_classes: dict[str, dict | Exception] = {}
        self.created: list[dict] = []
        self.deleted: list[str] = []
        self.source = {
            "metadata": {"name": SANDBOX_ID, "namespace": "default", "uid": "source-uid"},
            "spec": {"replicas": 1},
        }
        self.pods = [{
            "metadata": {
                "name": "source-pod", "namespace": "default", "uid": "pod-uid",
                "ownerReferences": [{
                    "apiVersion": "sandbox.opensandbox.io/v1alpha1", "kind": "BatchSandbox",
                    "name": SANDBOX_ID, "uid": "source-uid", "controller": True,
                }],
            },
            "spec": {
                "runtimeClassName": runtime_class, "nodeName": "test-node",
                "containers": [{"name": "sandbox", "image": "test/with-execd:1"}],
            },
            "status": {"phase": "Running", "conditions": [{"type": "Ready", "status": "True"}]},
        }]

    def create_custom_object(self, *, group: str, version: str, namespace: str, plural: str, body: dict):
        self.created.append(deepcopy(body))
        name = body["metadata"]["name"]
        if name in self.objects:
            raise ApiException(status=409, reason="Already Exists")
        stored = deepcopy(body)
        self.objects[name] = stored
        return stored

    def get_custom_object(self, *, group: str, version: str, namespace: str, plural: str, name: str, fresh: bool = False):
        if plural == "batchsandboxes":
            if self.source and self.source["metadata"]["name"] == name:
                return deepcopy(self.source)
            return None
        obj = self.objects.get(name)
        return deepcopy(obj) if obj is not None else None

    def list_pods(self, *, namespace, label_selector=""):
        return deepcopy(self.pods)

    def delete_custom_object(self, *, group: str, version: str, namespace: str, plural: str, name: str, **kwargs):
        self.deleted.append(name)
        if name not in self.objects:
            raise ApiException(status=404, reason="Not Found")
        del self.objects[name]


class TransientGetK8sClient(FakeK8sClient):
    def __init__(self, *, failures: int) -> None:
        super().__init__()
        self.failures = failures

    def get_custom_object(self, *, group: str, version: str, namespace: str, plural: str, name: str, fresh: bool = False):
        if plural == "sandboxsnapshots" and self.failures > 0:
            self.failures -= 1
            raise ApiException(status=500, reason="temporary apiserver error")
        return super().get_custom_object(
            group=group,
            version=version,
            namespace=namespace,
            plural=plural,
            name=name,
        )


class TransientThenReadyK8sClient(TransientGetK8sClient):
    def get_custom_object(self, *, group: str, version: str, namespace: str, plural: str, name: str, fresh: bool = False):
        obj = super().get_custom_object(
            group=group,
            version=version,
            namespace=namespace,
            plural=plural,
            name=name,
        )
        if plural == "sandboxsnapshots" and obj is not None:
            obj["status"] = {
                "phase": "Succeed",
                "containers": [
                    {"containerName": "sandbox", "imageUri": "registry/sandbox:snap"},
                ],
            }
            self.objects[name] = deepcopy(obj)
        return obj


def _snapshot_cr(*, phase: str, containers: list[dict] | None = None, sandbox_id: str = SANDBOX_ID) -> dict:
    name = build_public_snapshot_name(SNAPSHOT_ID)
    return {
        "apiVersion": "sandbox.opensandbox.io/v1alpha1",
        "kind": "SandboxSnapshot",
        "metadata": {
            "name": name,
            "namespace": "default",
            "labels": {
                "opensandbox.io/snapshot-id": SNAPSHOT_ID,
                "opensandbox.io/source-sandbox-id": sandbox_id,
                "opensandbox.io/snapshot-scope": "public",
            },
        },
        "spec": {
            "sandboxName": sandbox_id,
        },
        "status": {
            "phase": phase,
            "containers": containers or [],
        },
    }


class WatchRecordingK8sClient(FakeK8sClient):
    """FakeK8sClient that records watch handlers for reactor tests."""

    def __init__(self) -> None:
        super().__init__()
        self.watch_calls: list[tuple[str, str, str, str]] = []
        self.watch_handlers: list = []
        self.stopped = 0

    def watch_custom_objects(self, group, version, namespace, plural, event_handler):
        self.watch_calls.append((group, version, namespace, plural))
        self.watch_handlers.append(event_handler)
        return object()

    def stop_informers(self) -> None:
        self.stopped += 1


def test_public_snapshot_name_and_tag_are_derived_from_snapshot_id() -> None:
    assert build_public_snapshot_name(SNAPSHOT_ID) == f"osb-snap-{SNAPSHOT_HEX}"
    assert build_public_snapshot_tag(SNAPSHOT_ID) == f"snap-{SNAPSHOT_HEX}"


def test_preflight_rejects_gvisor_runtimeclass_before_snapshot_cr_creation() -> None:
    k8s_client = FakeK8sClient()
    k8s_client.workloads[SANDBOX_ID] = {
        "spec": {"template": {"spec": {"runtimeClassName": "sandboxed"}}},
    }
    k8s_client.pods[f"{SANDBOX_ID}-0"] = {
        "spec": {"runtimeClassName": "sandboxed"},
        "status": {"phase": "Running"},
    }
    k8s_client.runtime_classes["sandboxed"] = {"handler": "runsc"}
    runtime = KubernetesSnapshotRuntime(k8s_client, namespace="default")

    with pytest.raises(SnapshotRuntimeUnsupportedError, match="gVisor"):
        runtime.preflight_create_snapshot(SANDBOX_ID)

    assert k8s_client.created == []


def test_supports_synchronous_create() -> None:
    runtime = KubernetesSnapshotRuntime(FakeK8sClient(), namespace="default")

    assert runtime.supports_create_snapshot() is True
    assert runtime.supports_synchronous_create() is True


def test_preflight_allows_non_gvisor_runtimeclass() -> None:
    k8s_client = FakeK8sClient()
    k8s_client.workloads[SANDBOX_ID] = {
        "spec": {"template": {"spec": {"runtimeClassName": "native"}}},
    }
    k8s_client.pods[f"{SANDBOX_ID}-0"] = {
        "spec": {"runtimeClassName": "native"},
        "status": {"phase": "Running"},
    }
    k8s_client.runtime_classes["native"] = {"handler": "runc"}
    runtime = KubernetesSnapshotRuntime(k8s_client, namespace="default")

    runtime.preflight_create_snapshot(SANDBOX_ID)

    assert k8s_client.created == []


def test_preflight_uses_allocated_pool_pod_runtimeclass() -> None:
    k8s_client = FakeK8sClient()
    k8s_client.workloads[SANDBOX_ID] = {
        "metadata": {
            "annotations": {
                "sandbox.opensandbox.io/alloc-status": (
                    '{"pods":["pool-pod-1"],"poolRef":"gvisor-pool"}'
                ),
            },
        },
        "spec": {"poolRef": "gvisor-pool"},
    }
    k8s_client.pods["pool-pod-1"] = {
        "spec": {"runtimeClassName": "sandboxed"},
        "status": {"phase": "Running"},
    }
    k8s_client.runtime_classes["sandboxed"] = {"handler": "runsc"}
    runtime = KubernetesSnapshotRuntime(k8s_client, namespace="default")

    with pytest.raises(SnapshotRuntimeUnsupportedError, match="gVisor"):
        runtime.preflight_create_snapshot(SANDBOX_ID)

    assert k8s_client.created == []


def test_preflight_skips_pool_pod_released_back_to_the_pool() -> None:
    k8s_client = FakeK8sClient()
    k8s_client.workloads[SANDBOX_ID] = {
        "metadata": {
            "annotations": {
                "sandbox.opensandbox.io/alloc-status": (
                    '{"pods":["pool-pod-1","pool-pod-2"],"poolRef":"pool-a"}'
                ),
                "sandbox.opensandbox.io/alloc-release": '{"pods":["pool-pod-1"]}',
            },
        },
        "spec": {"poolRef": "pool-a"},
    }
    # The released pod may already serve another sandbox; it must not be used.
    k8s_client.pods["pool-pod-1"] = {
        "spec": {"runtimeClassName": "sandboxed"},
        "status": {"phase": "Running"},
    }
    k8s_client.pods["pool-pod-2"] = {"spec": {}, "status": {"phase": "Running"}}
    k8s_client.runtime_classes["sandboxed"] = {"handler": "runsc"}
    runtime = KubernetesSnapshotRuntime(k8s_client, namespace="default")

    runtime.preflight_create_snapshot(SANDBOX_ID)


def _single_pod_client(pod_spec: dict, *, phase: str = "Running") -> FakeK8sClient:
    k8s_client = FakeK8sClient()
    k8s_client.workloads[SANDBOX_ID] = {"spec": {"template": {"spec": pod_spec}}}
    k8s_client.pods[f"{SANDBOX_ID}-0"] = {"spec": pod_spec, "status": {"phase": phase}}
    return k8s_client


@pytest.mark.parametrize(
    ("pod_spec", "phase", "runtime_classes", "reason"),
    [
        (
            {"runtimeClassName": "sandboxed"},
            "Pending",
            {"sandboxed": {"handler": "runsc"}},
            "no running source Pod was found.",
        ),
        (
            {"runtimeClassName": "sandboxed"},
            "Running",
            {"sandboxed": {"handler": ""}},
            "RuntimeClass 'sandboxed' has no handler.",
        ),
        (
            {"runtimeClassName": ""},
            "Running",
            {},
            "source Pod has an invalid RuntimeClass name.",
        ),
    ],
    ids=["no-running-pod", "no-handler", "invalid-name"],
)
def test_preflight_fails_closed_when_source_runtime_cannot_be_verified(
    pod_spec: dict,
    phase: str,
    runtime_classes: dict,
    reason: str,
) -> None:
    k8s_client = _single_pod_client(pod_spec, phase=phase)
    k8s_client.runtime_classes.update(runtime_classes)
    runtime = KubernetesSnapshotRuntime(k8s_client, namespace="default")

    with pytest.raises(SnapshotRuntimePreflightError) as exc_info:
        runtime.preflight_create_snapshot(SANDBOX_ID)

    assert str(exc_info.value) == (
        f"Cannot verify snapshot runtime for sandbox {SANDBOX_ID}: {reason}"
    )
    assert k8s_client.created == []


@pytest.mark.parametrize(
    ("runtime_classes", "cause_type"),
    [
        ({"sandboxed": ApiException(status=403, reason="Forbidden")}, ApiException),
        ({"sandboxed": ProtocolError("Connection aborted.")}, ProtocolError),
        ({}, ApiException),
    ],
    ids=["forbidden", "unreachable", "missing"],
)
def test_preflight_fails_closed_when_runtime_class_cannot_be_read(
    runtime_classes: dict,
    cause_type: type[Exception],
) -> None:
    k8s_client = _single_pod_client({"runtimeClassName": "sandboxed"})
    k8s_client.runtime_classes.update(runtime_classes)
    runtime = KubernetesSnapshotRuntime(k8s_client, namespace="default")

    with pytest.raises(SnapshotRuntimePreflightError) as exc_info:
        runtime.preflight_create_snapshot(SANDBOX_ID)

    assert str(exc_info.value) == f"Cannot verify snapshot runtime for sandbox {SANDBOX_ID}."
    assert isinstance(exc_info.value.__cause__, cause_type)
    assert k8s_client.created == []


def test_create_snapshot_creates_cr_and_maps_succeed_to_ready() -> None:
    k8s_client = FakeK8sClient()
    snapshot_name = build_public_snapshot_name(SNAPSHOT_ID)
    k8s_client.objects[snapshot_name] = _snapshot_cr(
        phase="Succeed",
        containers=[
            {"containerName": "egress", "imageUri": "registry/egress:snap"},
            {"containerName": "sandbox", "imageUri": "registry/sandbox:snap"},
        ],
    )
    runtime = KubernetesSnapshotRuntime(
        k8s_client,
        namespace="default",
    )

    status = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID)

    assert k8s_client.created == [
        {
            "apiVersion": "sandbox.opensandbox.io/v1alpha1",
            "kind": "SandboxSnapshot",
            "metadata": {
                "name": snapshot_name,
                "namespace": "default",
                "labels": {
                    "opensandbox.io/snapshot-id": SNAPSHOT_ID,
                    "opensandbox.io/source-sandbox-id": SANDBOX_ID,
                    "opensandbox.io/snapshot-scope": "public",
                },
            },
            "spec": {
                "sandboxName": SANDBOX_ID,
            },
        }
    ]
    assert status.state == SnapshotState.READY
    assert status.image == "registry/sandbox:snap"
    assert status.reason == "snapshot_runtime_ready"


def test_inspect_snapshot_keeps_pending_snapshot_creating() -> None:
    k8s_client = FakeK8sClient()
    k8s_client.objects[build_public_snapshot_name(SNAPSHOT_ID)] = _snapshot_cr(phase="Committing")
    runtime = KubernetesSnapshotRuntime(k8s_client, namespace="default")

    status = runtime.inspect_snapshot(SNAPSHOT_ID)

    assert status.state == SnapshotState.CREATING
    assert status.reason == "snapshot_runtime_in_progress"


def test_inspect_snapshot_rejects_qemu_snapshot_without_public_restore_plan() -> None:
    k8s_client = FakeK8sClient()
    snapshot = _snapshot_cr(
        phase="Succeed",
        containers=[{"containerName": "sandbox", "imageUri": "registry/sandbox:snap"}],
    )
    snapshot["status"]["format"] = "qemu-v1"
    k8s_client.objects[build_public_snapshot_name(SNAPSHOT_ID)] = snapshot
    runtime = KubernetesSnapshotRuntime(k8s_client, namespace="default")

    status = runtime.inspect_snapshot(SNAPSHOT_ID)

    assert status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_restore_qemu_not_supported"
    assert "BatchSandbox pause/resume" in (status.message or "")


def test_inspect_snapshot_maps_failed_condition() -> None:
    k8s_client = FakeK8sClient()
    failed = _snapshot_cr(phase="Failed")
    failed["status"]["conditions"] = [
        {
            "type": "Failed",
            "status": "True",
            "reason": "CommitJobFailed",
            "message": "commit job failed",
        }
    ]
    k8s_client.objects[build_public_snapshot_name(SNAPSHOT_ID)] = failed
    runtime = KubernetesSnapshotRuntime(k8s_client, namespace="default")

    status = runtime.inspect_snapshot(SNAPSHOT_ID)

    assert status.state == SnapshotState.FAILED
    assert status.reason == "CommitJobFailed"
    assert status.message == "commit job failed"


def test_inspect_snapshot_keeps_transient_read_error_creating() -> None:
    k8s_client = TransientGetK8sClient(failures=1)
    runtime = KubernetesSnapshotRuntime(k8s_client, namespace="default")

    status = runtime.inspect_snapshot(SNAPSHOT_ID)

    assert status.state == SnapshotState.CREATING
    assert status.reason == "snapshot_runtime_inspect_failed"
    assert "temporary apiserver error" in (status.message or "")


def test_create_snapshot_converges_once_runtime_reads_stop_failing() -> None:
    k8s_client = TransientThenReadyK8sClient(failures=1)
    runtime = KubernetesSnapshotRuntime(k8s_client, namespace="default")

    submitted = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID)
    first_read = runtime.inspect_snapshot(SNAPSHOT_ID)
    converged = runtime.inspect_snapshot(SNAPSHOT_ID)

    assert submitted.state == SnapshotState.CREATING
    assert first_read.state == SnapshotState.CREATING
    assert converged.state == SnapshotState.READY
    assert converged.image == "registry/sandbox:snap"


def test_postgresql_ha_observation_error_keeps_snapshot_creating() -> None:
    k8s_client = TransientGetK8sClient(failures=1)
    runtime = KubernetesSnapshotRuntime(
        k8s_client,
        namespace="default",
        postgresql_ha_enabled=True,
    )

    status = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID)

    assert status.state == SnapshotState.CREATING
    assert status.reason == "snapshot_runtime_inspect_failed"
    assert k8s_client.created == []


def test_postgresql_ha_observes_existing_cr_before_create() -> None:
    k8s_client = FakeK8sClient()
    k8s_client.objects[build_public_snapshot_name(SNAPSHOT_ID)] = _snapshot_cr(
        phase="Succeed",
        containers=[
            {"containerName": "sandbox", "imageUri": "registry/sandbox:snap"},
        ],
    )
    runtime = KubernetesSnapshotRuntime(
        k8s_client,
        namespace="default",
        postgresql_ha_enabled=True,
    )

    status = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID)

    assert status.state == SnapshotState.READY
    assert k8s_client.created == []


def test_postgresql_ha_can_create_cr_missing_after_creator_crash() -> None:
    k8s_client = TransientThenReadyK8sClient(failures=0)
    runtime = KubernetesSnapshotRuntime(
        k8s_client,
        namespace="default",
        postgresql_ha_enabled=True,
    )

    recovered = runtime.inspect_snapshot(SNAPSHOT_ID)
    submitted = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID)
    converged = runtime.inspect_snapshot(SNAPSHOT_ID)

    assert recovered.state == SnapshotState.CREATING
    assert recovered.reason == "snapshot_recovery_missing_snapshot"
    assert submitted.state == SnapshotState.CREATING
    assert converged.state == SnapshotState.READY
    assert len(k8s_client.created) == 1


def test_postgresql_ha_submitted_create_stays_creating_without_terminal_cr() -> None:
    k8s_client = FakeK8sClient()
    runtime = KubernetesSnapshotRuntime(
        k8s_client,
        namespace="default",
        postgresql_ha_enabled=True,
    )

    status = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID)

    assert status.state == SnapshotState.CREATING
    assert status.reason == "snapshot_runtime_submitted"


def test_start_status_watch_registers_namespaces_and_invokes_callback() -> None:
    k8s_client = WatchRecordingK8sClient()
    runtime = KubernetesSnapshotRuntime(k8s_client, namespace="default")
    observed: list[tuple[str, str]] = []

    runtime.start_status_watch(
        lambda snapshot_id, namespace: observed.append((snapshot_id, namespace)),
        namespaces=["tenant-a", None],
    )
    k8s_client.watch_handlers[0]("MODIFIED", _snapshot_cr(phase="Succeed"))
    k8s_client.watch_handlers[0]("DELETED", _snapshot_cr(phase="Succeed"))

    assert k8s_client.watch_calls == [
        ("sandbox.opensandbox.io", "v1alpha1", "default", "sandboxsnapshots"),
        ("sandbox.opensandbox.io", "v1alpha1", "tenant-a", "sandboxsnapshots"),
    ]
    assert observed == [(SNAPSHOT_ID, "default"), (SNAPSHOT_ID, "default")]


def test_status_watch_ignores_objects_without_snapshot_label() -> None:
    k8s_client = WatchRecordingK8sClient()
    runtime = KubernetesSnapshotRuntime(k8s_client, namespace="default")
    observed: list[tuple[str, str]] = []

    runtime.start_status_watch(lambda snapshot_id, ns: observed.append((snapshot_id, ns)))
    k8s_client.watch_handlers[0]("MODIFIED", {"metadata": {"name": "other", "namespace": "default"}})
    k8s_client.watch_handlers[0]("SYNC", "not-a-dict")

    assert observed == []


def test_create_snapshot_registers_namespace_watch_when_sync_started() -> None:
    k8s_client = WatchRecordingK8sClient()
    runtime = KubernetesSnapshotRuntime(k8s_client, namespace="default")
    runtime.start_status_watch(lambda snapshot_id, namespace: None)

    runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID, namespace="tenant-b")

    watched = [call[2] for call in k8s_client.watch_calls]
    assert watched == ["default", "tenant-b"]


def test_close_stops_informers_when_client_supports_it() -> None:
    k8s_client = WatchRecordingK8sClient()
    runtime = KubernetesSnapshotRuntime(k8s_client, namespace="default")

    runtime.close()

    assert k8s_client.stopped == 1


def test_delete_snapshot_deletes_cr_and_ignores_missing_cr() -> None:
    k8s_client = FakeK8sClient()
    k8s_client.objects[build_public_snapshot_name(SNAPSHOT_ID)] = _snapshot_cr(phase="Succeed")
    runtime = KubernetesSnapshotRuntime(k8s_client, namespace="default")

    runtime.delete_snapshot(SNAPSHOT_ID)
    runtime.delete_snapshot(SNAPSHOT_ID)

    assert k8s_client.deleted == [build_public_snapshot_name(SNAPSHOT_ID)]


def test_create_snapshot_submits_without_waiting_for_terminal_status() -> None:
    k8s_client = FakeK8sClient()
    snapshot_name = build_public_snapshot_name(SNAPSHOT_ID)
    runtime = KubernetesSnapshotRuntime(k8s_client, namespace="default")

    status = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID)

    assert k8s_client.created, "the SandboxSnapshot CR must be persisted"
    assert k8s_client.objects[snapshot_name]["spec"]["sandboxName"] == SANDBOX_ID
    assert status.state == SnapshotState.CREATING
    assert status.reason == "snapshot_runtime_submitted"


def test_create_snapshot_fails_when_existing_cr_points_to_different_sandbox() -> None:
    k8s_client = FakeK8sClient()
    k8s_client.objects[build_public_snapshot_name(SNAPSHOT_ID)] = _snapshot_cr(
        phase="Pending",
        sandbox_id="different-sandbox",
    )
    runtime = KubernetesSnapshotRuntime(
        k8s_client,
        namespace="default",
    )

    status = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID)

    assert status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_runtime_conflict"
    assert "different source sandbox" in (status.message or "")


def test_postgresql_ha_rejects_existing_cr_without_source_sandbox() -> None:
    k8s_client = FakeK8sClient()
    snapshot = _snapshot_cr(phase="Pending")
    snapshot["spec"] = {}
    k8s_client.objects[build_public_snapshot_name(SNAPSHOT_ID)] = snapshot
    runtime = KubernetesSnapshotRuntime(
        k8s_client,
        namespace="default",
        postgresql_ha_enabled=True,
    )

    status = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID)

    assert status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_runtime_conflict"


def test_create_snapshot_marks_ambiguous_multi_container_restore_failed() -> None:
    k8s_client = FakeK8sClient()
    k8s_client.objects[build_public_snapshot_name(SNAPSHOT_ID)] = _snapshot_cr(
        phase="Succeed",
        containers=[
            {"containerName": "worker", "imageUri": "registry/worker:snap"},
            {"containerName": "sidecar", "imageUri": "registry/sidecar:snap"},
        ],
    )
    runtime = KubernetesSnapshotRuntime(
        k8s_client,
        namespace="default",
    )

    status = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID)

    assert status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_restore_image_ambiguous"


def _vm_snapshot_cr(
    *,
    phase: str,
    sandbox_id: str = SANDBOX_ID,
    deletion_timestamp: str | None = None,
    status_fields: dict | None = None,
) -> dict:
    cr = _snapshot_cr(phase=phase, sandbox_id=sandbox_id)
    cr["spec"]["policy"] = {"type": "VMSnapshot"}
    cr["spec"]["runtimeClassName"] = "kata-firecracker"
    metadata = cr["metadata"]
    metadata.update({"uid": "test-snapshot-uid", "generation": 1})
    cr["status"]["observedGeneration"] = 1
    if deletion_timestamp is not None:
        metadata["deletionTimestamp"] = deletion_timestamp
    if status_fields:
        cr["status"].update(status_fields)
    return cr


def test_inspect_vm_snapshot_bypasses_stale_informer_ready_cache() -> None:
    from opensandbox_server.services.k8s.client import K8sClient

    client = K8sClient.__new__(K8sClient)
    stale = _vm_snapshot_cr(phase="Succeed", status_fields={"artifactUri": "s3://test/archive.tar"})
    client._get_informer = lambda *args: SimpleNamespace(has_synced=True, get=lambda name: stale)
    client._read_limiter = None

    def missing(**kwargs):
        raise ApiException(status=404, reason="Not Found")

    client.get_custom_objects_api = lambda: SimpleNamespace(get_namespaced_custom_object=missing)
    runtime = KubernetesSnapshotRuntime(client, namespace="default")

    current = runtime.inspect_snapshot(SNAPSHOT_ID)

    assert current.state is SnapshotState.FAILED
    assert current.reason == "snapshot_recovery_missing_snapshot"


def test_delete_snapshot_waits_for_finalizer_removal() -> None:
    client = FakeK8sClient()
    name = build_public_snapshot_name(SNAPSHOT_ID)
    client.objects[name] = _vm_snapshot_cr(phase="Succeed")
    client.objects[name]["metadata"]["resourceVersion"] = "1"

    def request_deletion(**kwargs):
        if name not in client.objects:
            raise ApiException(status=404, reason="Not Found")
        client.objects[name]["metadata"]["deletionTimestamp"] = "2026-11-16T09:00:00Z"

    client.delete_custom_object = request_deletion
    runtime = KubernetesSnapshotRuntime(
        client,
        namespace="default",
        delete_wait_timeout_seconds=0,
        poll_interval_seconds=0,
    )
    assert runtime.delete_snapshot(SNAPSHOT_ID, expected_uid="test-snapshot-uid") is False
    del client.objects[name]
    assert runtime.delete_snapshot(SNAPSHOT_ID) is True


def test_delete_snapshot_waits_until_finalizer_cleanup_finishes() -> None:
    client = FakeK8sClient()
    name = build_public_snapshot_name(SNAPSHOT_ID)
    client.objects[name] = _vm_snapshot_cr(phase="Succeed")
    client.objects[name]["metadata"]["resourceVersion"] = "1"
    confirmation_reads = 0
    original_get = client.get_custom_object

    def get_until_finalizer_finishes(**kwargs):
        nonlocal confirmation_reads
        obj = original_get(**kwargs)
        if kwargs["plural"] == "sandboxsnapshots" and obj is not None:
            confirmation_reads += 1
            # The first confirmation still observes the CR terminating; the
            # next read represents the finalizer having completed cleanup.
            if confirmation_reads >= 3:
                client.objects.pop(name, None)
                return None
        return obj

    def request_deletion(**kwargs):
        if name not in client.objects:
            raise ApiException(status=404, reason="Not Found")
        client.objects[name]["metadata"]["deletionTimestamp"] = "2026-11-16T09:00:00Z"

    client.get_custom_object = get_until_finalizer_finishes
    client.delete_custom_object = request_deletion
    runtime = KubernetesSnapshotRuntime(
        client,
        namespace="default",
        wait_timeout_seconds=0.1,
        poll_interval_seconds=0,
    )

    assert runtime.delete_snapshot(SNAPSHOT_ID, expected_uid="test-snapshot-uid") is True
    assert confirmation_reads >= 3


def test_delete_rootfs_does_not_poll_for_finalizers(monkeypatch) -> None:
    client = FakeK8sClient()
    name = build_public_snapshot_name(SNAPSHOT_ID)
    client.objects[name] = _snapshot_cr(phase="Succeed")
    client.delete_custom_object = lambda **kwargs: None
    sleep = Mock()
    monkeypatch.setattr("opensandbox_server.services.k8s.snapshot_runtime.time.sleep", sleep)
    clock = Mock(side_effect=[0.0, 0.0, 30.0])
    monkeypatch.setattr("opensandbox_server.services.k8s.snapshot_runtime.time.monotonic", clock)

    assert KubernetesSnapshotRuntime(client, namespace="default").delete_snapshot(SNAPSHOT_ID) is False
    sleep.assert_not_called()


def test_delete_vm_checks_for_completion_when_concurrent_delete_conflicts(monkeypatch) -> None:
    client = FakeK8sClient()
    name = build_public_snapshot_name(SNAPSHOT_ID)
    client.objects[name] = _vm_snapshot_cr(phase="Succeed")
    client.objects[name]["metadata"]["resourceVersion"] = "1"

    def concurrent_delete(**kwargs):
        client.objects[name]["metadata"].update(resourceVersion="2", deletionTimestamp="2026-11-25T00:00:00Z")
        raise ApiException(status=409)

    client.delete_custom_object = concurrent_delete
    monkeypatch.setattr("opensandbox_server.services.k8s.snapshot_runtime.time.sleep", lambda _: client.objects.pop(name))

    assert KubernetesSnapshotRuntime(client, namespace="default").delete_snapshot(
        SNAPSHOT_ID, expected_uid="test-snapshot-uid",
    ) is True


@pytest.mark.parametrize("status_code", [409])
def test_delete_snapshot_maps_api_conflict_to_pending(status_code: int) -> None:
    client = FakeK8sClient()
    name = build_public_snapshot_name(SNAPSHOT_ID)
    client.objects[name] = _snapshot_cr(phase="Succeed")

    def conflict(**kwargs):
        raise ApiException(status=status_code, reason="Conflict")

    client.delete_custom_object = conflict
    assert KubernetesSnapshotRuntime(client, namespace="default").delete_snapshot(SNAPSHOT_ID) is False


def test_delete_snapshot_maps_api_outage_to_unavailable() -> None:
    client = FakeK8sClient()
    name = build_public_snapshot_name(SNAPSHOT_ID)
    client.objects[name] = _snapshot_cr(phase="Succeed")

    def outage(**kwargs):
        raise ApiException(status=503, reason="Unavailable")

    client.delete_custom_object = outage
    with pytest.raises(SnapshotRuntimeUnavailable):
        KubernetesSnapshotRuntime(client, namespace="default").delete_snapshot(SNAPSHOT_ID)


@pytest.mark.parametrize("operation", ["initial_read", "delete", "confirmation_read"])
@pytest.mark.parametrize("failure", [ApiException(status=503), TimeoutError("request timed out")])
def test_delete_snapshot_maps_each_request_outage_to_unavailable(operation, failure) -> None:
    client = FakeK8sClient()
    name = build_public_snapshot_name(SNAPSHOT_ID)
    client.objects[name] = _snapshot_cr(phase="Succeed")
    original_get = client.get_custom_object
    reads = 0

    def get(**kwargs):
        nonlocal reads
        reads += 1
        if operation == "initial_read" or operation == "confirmation_read" and reads == 2:
            raise failure
        return original_get(**kwargs)

    def delete(**kwargs):
        if operation == "delete":
            raise failure

    client.get_custom_object = get
    client.delete_custom_object = delete
    with pytest.raises(SnapshotRuntimeUnavailable):
        KubernetesSnapshotRuntime(client, namespace="default").delete_snapshot(SNAPSHOT_ID)


@pytest.mark.parametrize("field,value", [
    ("uid", ""), ("generation", 2), ("generation", None),
])
def test_vm_ready_requires_valid_cr_identity_and_current_generation(field, value) -> None:
    client = FakeK8sClient()
    cr = _vm_snapshot_cr(phase="Succeed", status_fields={"artifactUri": "s3://test/archive.tar"})
    cr["metadata"][field] = value
    client.objects[build_public_snapshot_name(SNAPSHOT_ID)] = cr

    current = KubernetesSnapshotRuntime(client, namespace="default").inspect_snapshot(SNAPSHOT_ID)

    assert current.state is SnapshotState.FAILED
    assert current.reason == "RUNTIME_INCOMPATIBLE"


def test_create_vm_snapshot_rejected_when_gate_disabled_by_default() -> None:
    """The VM snapshot feature gate is disabled by default: an explicit
    VMSnapshot create must be rejected synchronously with the stable
    CAPABILITY_NOT_SUPPORTED code and must not submit any CR (no 15-minute
    Creating wait; mirrors the Docker/Flux VM capability semantics)."""
    k8s_client = FakeK8sClient()
    runtime = KubernetesSnapshotRuntime(
        k8s_client,
        namespace="default",
        wait_timeout_seconds=0,
        poll_interval_seconds=0,
    )

    status = runtime.create_snapshot(
        SNAPSHOT_ID,
        SANDBOX_ID,
        spec=SnapshotCreateSpec(
            snapshot_type=SnapshotType.VM_SNAPSHOT,
            runtime_class_name="kata-firecracker",
        ),
    )

    assert status.state == SnapshotState.FAILED
    assert status.error_code == "CAPABILITY_NOT_SUPPORTED"
    assert status.reason == "CAPABILITY_NOT_SUPPORTED"
    assert status.message
    assert k8s_client.created == [], "disabled gate must not submit a SandboxSnapshot CR"


def test_create_vm_snapshot_rejected_when_gate_explicitly_disabled() -> None:
    k8s_client = FakeK8sClient()
    runtime = KubernetesSnapshotRuntime(
        k8s_client,
        namespace="default",
        wait_timeout_seconds=0,
        poll_interval_seconds=0,
        enable_vm_snapshot=False,
    )

    status = runtime.create_snapshot(
        SNAPSHOT_ID,
        SANDBOX_ID,
        spec=SnapshotCreateSpec(
            snapshot_type=SnapshotType.VM_SNAPSHOT,
            runtime_class_name="kata-firecracker",
        ),
    )

    assert status.state == SnapshotState.FAILED
    assert status.error_code == "CAPABILITY_NOT_SUPPORTED"
    assert k8s_client.created == []


def test_create_rootfs_snapshot_unchanged_when_gate_disabled() -> None:
    """Rootfs keeps the synchronous wait path regardless of the VM gate."""
    k8s_client = FakeK8sClient()
    k8s_client.objects[build_public_snapshot_name(SNAPSHOT_ID)] = _snapshot_cr(
        phase="Succeed",
        containers=[{"containerName": "sandbox", "imageUri": "registry/sandbox:snap"}],
    )
    runtime = KubernetesSnapshotRuntime(
        k8s_client,
        namespace="default",
        wait_timeout_seconds=0,
        poll_interval_seconds=0,
    )

    status = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID)

    assert status.state == SnapshotState.READY
    assert status.image == "registry/sandbox:snap"
    assert len(k8s_client.created) == 1


def test_create_vm_snapshot_submits_cr_and_returns_creating_without_waiting() -> None:
    k8s_client = FakeK8sClient(runtime_class="kata-firecracker")
    runtime = KubernetesSnapshotRuntime(
        k8s_client,
        namespace="default",
        wait_timeout_seconds=0,
        poll_interval_seconds=0,
        enable_vm_snapshot=True,
        vm_runtime_class_name="kata-firecracker",
    )

    status = runtime.create_snapshot(
        SNAPSHOT_ID,
        SANDBOX_ID,
        spec=SnapshotCreateSpec(
            snapshot_type=SnapshotType.VM_SNAPSHOT,
            runtime_class_name="kata-firecracker",
        ),
    )

    # Exactly one CR submission; with wait_timeout_seconds=0 any polling to a
    # terminal phase would fail, so a CREATING result proves the VM path
    # returns immediately after submission.
    assert len(k8s_client.created) == 1
    submitted = k8s_client.created[0]
    assert submitted["spec"]["policy"] == {"type": "VMSnapshot"}
    assert submitted["spec"]["runtimeClassName"] == "kata-firecracker"
    assert submitted["metadata"]["labels"]["opensandbox.io/snapshot-type"] == "vm"
    assert status.state == SnapshotState.CREATING
    assert status.reason == "snapshot_runtime_in_progress"


def test_create_vm_snapshot_is_idempotent_when_existing_cr_matches() -> None:
    k8s_client = FakeK8sClient(runtime_class="kata-firecracker")
    k8s_client.objects[build_public_snapshot_name(SNAPSHOT_ID)] = _vm_snapshot_cr(phase="Pending")
    runtime = KubernetesSnapshotRuntime(
        k8s_client,
        namespace="default",
        wait_timeout_seconds=0,
        poll_interval_seconds=0,
        enable_vm_snapshot=True,
        vm_runtime_class_name="kata-firecracker",
    )

    status = runtime.create_snapshot(
        SNAPSHOT_ID,
        SANDBOX_ID,
        spec=SnapshotCreateSpec(
            snapshot_type=SnapshotType.VM_SNAPSHOT,
            runtime_class_name="kata-firecracker",
        ),
    )

    # The create call hit the 409 path; the runtime returns the current
    # CREATING view without waiting for a terminal phase.
    assert status.state == SnapshotState.CREATING
    assert status.reason == "snapshot_runtime_in_progress"


def test_create_vm_snapshot_rejects_existing_cr_for_different_source_sandbox() -> None:
    k8s_client = FakeK8sClient(runtime_class="kata-firecracker")
    k8s_client.objects[build_public_snapshot_name(SNAPSHOT_ID)] = _vm_snapshot_cr(
        phase="Pending",
        sandbox_id="different-sandbox",
    )
    runtime = KubernetesSnapshotRuntime(
        k8s_client,
        namespace="default",
        wait_timeout_seconds=0,
        poll_interval_seconds=0,
        enable_vm_snapshot=True,
        vm_runtime_class_name="kata-firecracker",
    )

    status = runtime.create_snapshot(
        SNAPSHOT_ID,
        SANDBOX_ID,
        spec=SnapshotCreateSpec(
            snapshot_type=SnapshotType.VM_SNAPSHOT,
            runtime_class_name="kata-firecracker",
        ),
    )

    assert status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_runtime_conflict"


def test_create_vm_snapshot_rejects_existing_cr_for_different_policy() -> None:
    k8s_client = FakeK8sClient(runtime_class="kata-firecracker")
    # Legacy Rootfs CR without a policy block, retried as VMSnapshot.
    k8s_client.objects[build_public_snapshot_name(SNAPSHOT_ID)] = _snapshot_cr(phase="Pending")
    runtime = KubernetesSnapshotRuntime(
        k8s_client,
        namespace="default",
        wait_timeout_seconds=0,
        poll_interval_seconds=0,
        enable_vm_snapshot=True,
        vm_runtime_class_name="kata-firecracker",
    )

    status = runtime.create_snapshot(
        SNAPSHOT_ID,
        SANDBOX_ID,
        spec=SnapshotCreateSpec(
            snapshot_type=SnapshotType.VM_SNAPSHOT,
            runtime_class_name="kata-firecracker",
        ),
    )

    assert status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_runtime_conflict"


def test_inspect_vm_snapshot_maps_succeed_status_metadata() -> None:
    k8s_client = FakeK8sClient()
    k8s_client.objects[build_public_snapshot_name(SNAPSHOT_ID)] = _vm_snapshot_cr(
        phase="Succeed",
        status_fields={
            "artifactUri": "s3://bucket/vm-snapshots/osb-snap-x/archive.tar",
            "artifactSizeBytes": 4096,
            "archiveSha256": "sha256:deadbeef",
            "runtimeFingerprint": {
                "runtimeClassName": "kata-firecracker",
                "kataCommit": "abc123",
            },
            "resources": {"cpu": 2000, "memory": 4096},
        },
    )
    runtime = KubernetesSnapshotRuntime(k8s_client, namespace="default")

    status = runtime.inspect_snapshot(SNAPSHOT_ID)

    assert status.state == SnapshotState.READY
    assert status.artifact is not None
    assert status.artifact.uri == "s3://bucket/vm-snapshots/osb-snap-x/archive.tar"
    assert status.artifact.digest == "sha256:deadbeef"
    assert status.artifact.size_bytes == 4096
    assert status.runtime_fingerprint == {
        "runtimeClassName": "kata-firecracker",
        "kataCommit": "abc123",
    }
    assert status.resources == {"cpu": 2000, "memory": 4096}
    assert status.runtime_class_name == "kata-firecracker"
    assert status.image is None


def test_inspect_vm_snapshot_maps_deletion_timestamp_to_deleting() -> None:
    k8s_client = FakeK8sClient()
    k8s_client.objects[build_public_snapshot_name(SNAPSHOT_ID)] = _vm_snapshot_cr(
        phase="Succeed",
        deletion_timestamp="2026-11-13T00:00:00Z",
        status_fields={
            "artifactUri": "s3://bucket/vm-snapshots/osb-snap-x/archive.tar",
        },
    )
    runtime = KubernetesSnapshotRuntime(k8s_client, namespace="default")

    status = runtime.inspect_snapshot(SNAPSHOT_ID)

    assert status.state == SnapshotState.DELETING


def test_inspect_vm_snapshot_maps_failed_error_code() -> None:
    k8s_client = FakeK8sClient()
    failed = _vm_snapshot_cr(
        phase="Failed",
        status_fields={"errorCode": "CHECKPOINT_TIMEOUT"},
    )
    failed["status"]["conditions"] = [
        {
            "type": "Failed",
            "status": "True",
            "reason": "CHECKPOINT_TIMEOUT",
            "message": "checkpoint timed out after 15m",
        }
    ]
    k8s_client.objects[build_public_snapshot_name(SNAPSHOT_ID)] = failed
    runtime = KubernetesSnapshotRuntime(k8s_client, namespace="default")

    status = runtime.inspect_snapshot(SNAPSHOT_ID)

    assert status.state == SnapshotState.FAILED
    assert status.error_code == "CHECKPOINT_TIMEOUT"
    assert status.reason == "CHECKPOINT_TIMEOUT"
    assert status.message == "checkpoint timed out after 15m"


def test_inspect_vm_snapshot_maps_missing_error_code_to_stable_default() -> None:
    k8s_client = FakeK8sClient()
    failed = _vm_snapshot_cr(phase="Failed")
    failed["status"]["conditions"] = [
        {
            "type": "Failed",
            "status": "True",
            "reason": "",
            "message": "",
        }
    ]
    k8s_client.objects[build_public_snapshot_name(SNAPSHOT_ID)] = failed
    runtime = KubernetesSnapshotRuntime(k8s_client, namespace="default")

    status = runtime.inspect_snapshot(SNAPSHOT_ID)

    assert status.state == SnapshotState.FAILED
    assert status.error_code == "CHECKPOINT_FAILED"
    assert status.reason == "CHECKPOINT_FAILED"


def test_inspect_vm_snapshot_without_artifact_uri_is_failed() -> None:
    k8s_client = FakeK8sClient()
    k8s_client.objects[build_public_snapshot_name(SNAPSHOT_ID)] = _vm_snapshot_cr(phase="Succeed")
    runtime = KubernetesSnapshotRuntime(k8s_client, namespace="default")

    status = runtime.inspect_snapshot(SNAPSHOT_ID)

    assert status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_runtime_missing_artifact"


def test_inspect_snapshot_keeps_rootfs_semantics_without_policy() -> None:
    k8s_client = FakeK8sClient()
    k8s_client.objects[build_public_snapshot_name(SNAPSHOT_ID)] = _snapshot_cr(
        phase="Succeed",
        containers=[
            {"containerName": "sandbox", "imageUri": "registry/sandbox:snap"},
        ],
    )
    runtime = KubernetesSnapshotRuntime(k8s_client, namespace="default")

    status = runtime.inspect_snapshot(SNAPSHOT_ID)

    # A Rootfs (legacy, policy-less) CR keeps the image-based mapping.
    assert status.state == SnapshotState.READY
    assert status.image == "registry/sandbox:snap"
    assert status.artifact is None
