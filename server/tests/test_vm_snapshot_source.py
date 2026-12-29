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

"""Source admission regressions; no real checkpoint is executed here."""

from copy import deepcopy

import pytest
from kubernetes.client import ApiException, V1Container, V1ObjectMeta, V1OwnerReference, V1Pod, V1PodCondition, V1PodSpec, V1PodStatus

from opensandbox_server.services.k8s.snapshot_runtime import KubernetesSnapshotRuntime
from opensandbox_server.services.snapshot_models import SnapshotState, SnapshotType
from opensandbox_server.services.snapshot_runtime import SnapshotCreateSpec
from tests.test_k8s_snapshot_runtime import FakeK8sClient, SANDBOX_ID, SNAPSHOT_ID


def source_client(runtime_class=None):
    client = FakeK8sClient()
    client.source = {
        "metadata": {"name": SANDBOX_ID, "namespace": "default", "uid": "source-uid"},
        "spec": {"replicas": 1},
    }
    client.pods = [{
        "metadata": {
            "name": "source-pod", "namespace": "default", "uid": "pod-uid",
            "ownerReferences": [{
                "apiVersion": "sandbox.opensandbox.io/v1alpha1", "kind": "BatchSandbox",
                "name": SANDBOX_ID, "uid": "source-uid", "controller": True,
            }],
        },
        "spec": {
            "runtimeClassName": runtime_class,
            "nodeName": "test-node",
            "containers": [{"name": "sandbox", "image": "test/with-execd:1"}],
        },
        "status": {"phase": "Running", "conditions": [{"type": "Ready", "status": "True"}]},
    }]
    return client


def create(client, snapshot_type=SnapshotType.VM_SNAPSHOT, runtime_class=None):
    return KubernetesSnapshotRuntime(
        client, namespace="default", enable_vm_snapshot=True,
        vm_runtime_class_name="verified-vm-class", rootfs_runtime_class_name="configured-gvisor",
        wait_timeout_seconds=0,
    ).create_snapshot(
        SNAPSHOT_ID, SANDBOX_ID,
        SnapshotCreateSpec(snapshot_type=snapshot_type, runtime_class_name=runtime_class),
    )


@pytest.mark.parametrize("source_class,requested_type,accepted", [
    (None, SnapshotType.ROOTFS, True),
    ("configured-gvisor", SnapshotType.ROOTFS, True),
    (None, SnapshotType.VM_SNAPSHOT, False),
    ("configured-gvisor", SnapshotType.VM_SNAPSHOT, False),
    ("verified-vm-class", SnapshotType.VM_SNAPSHOT, True),
    ("verified-vm-class", SnapshotType.ROOTFS, False),
    ("kata-fc-lookalike", SnapshotType.VM_SNAPSHOT, False),
    ("kata-fc-lookalike", SnapshotType.ROOTFS, False),
])
def test_snapshot_source_type_matrix(source_class, requested_type, accepted):
    client = source_client(source_class)
    result = create(client, requested_type)
    assert bool(client.created) is accepted
    if accepted and requested_type is SnapshotType.VM_SNAPSHOT:
        assert result.state is SnapshotState.CREATING
        assert client.created[0]["spec"]["runtimeClassName"] == source_class
    elif not accepted:
        assert result.state is SnapshotState.FAILED
        assert result.error_code == "CAPABILITY_NOT_SUPPORTED"


def test_omitted_type_does_not_send_vm_source_to_rootfs_committer():
    client = source_client("verified-vm-class")
    runtime = KubernetesSnapshotRuntime(client, namespace="default", wait_timeout_seconds=0)
    runtime._vm_runtime_class_name = "verified-vm-class"
    result = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID)
    assert result.error_code == "CAPABILITY_NOT_SUPPORTED"
    assert client.created == []


def test_omitted_type_is_classified_from_live_vm_source_when_gate_enabled():
    client = source_client("verified-vm-class")
    runtime = KubernetesSnapshotRuntime(
        client,
        namespace="default",
        enable_vm_snapshot=True,
        vm_runtime_class_name="verified-vm-class",
        rootfs_runtime_class_name="configured-gvisor",
        wait_timeout_seconds=0,
    )

    result = runtime.create_snapshot(SNAPSHOT_ID, SANDBOX_ID)

    assert result.state is SnapshotState.CREATING
    assert client.created[0]["spec"]["policy"] == {"type": "VMSnapshot"}
    assert client.created[0]["spec"]["runtimeClassName"] == "verified-vm-class"


@pytest.mark.parametrize("conditions", [
    None, [], [{"type": "Ready", "status": "False"}],
    [{"type": "Ready", "status": "Unknown"}],
    [{"type": "ContainersReady", "status": "True"}],
])
def test_running_but_unready_vm_source_submits_no_snapshot(conditions):
    client = source_client("verified-vm-class")
    client.pods[0]["status"]["conditions"] = conditions
    result = create(client)
    assert result.state is SnapshotState.FAILED
    assert result.error_code == "CAPABILITY_NOT_SUPPORTED"
    assert client.created == []


def test_ready_vm_source_can_submit_snapshot():
    client = source_client("verified-vm-class")
    client.pods[0]["status"]["conditions"] = [{"type": "Ready", "status": "True"}]
    assert create(client).state is SnapshotState.CREATING
    assert len(client.created) == 1


def test_rootfs_source_retains_running_only_admission():
    client = source_client()
    client.pods[0]["status"].pop("conditions", None)
    create(client, SnapshotType.ROOTFS)
    assert len(client.created) == 1


def test_source_runtime_comes_from_live_pod_not_template():
    client = source_client(None)
    client.source["spec"]["template"] = {"spec": {"runtimeClassName": "verified-vm-class"}}
    result = create(client)
    assert result.error_code == "CAPABILITY_NOT_SUPPORTED"
    assert client.created == []


def test_requested_runtime_class_cannot_override_live_source():
    client = source_client("verified-vm-class")
    result = create(client, runtime_class="different-class")
    assert result.error_code == "CAPABILITY_NOT_SUPPORTED"
    assert client.created == []


@pytest.mark.parametrize("mutation", [
    lambda c: c.source["spec"].update(poolRef="business-pool"),
    lambda c: c.source["spec"].update(replicas=2),
    lambda c: c.source["spec"].update(restoreFromSnapshot="previous-vm"),
    lambda c: c.pods.append(deepcopy(c.pods[0])),
    lambda c: c.pods[0]["spec"].update(initContainers=[{"name": "installer"}]),
    lambda c: c.pods[0]["spec"].update(ephemeralContainers=[{"name": "debug"}]),
    lambda c: c.pods[0]["spec"].update(volumes=[{"name": "data", "emptyDir": {}}]),
    lambda c: c.pods[0]["spec"].update(hostNetwork=True),
    lambda c: c.pods[0]["spec"].update(hostPID=True),
    lambda c: c.pods[0]["spec"].update(hostIPC=True),
    lambda c: c.pods[0]["spec"].update(shareProcessNamespace=True),
    lambda c: c.pods[0]["spec"]["containers"].append({"name": "sidecar"}),
    lambda c: c.pods[0]["spec"]["containers"][0].update(volumeMounts=[{"name": "data"}]),
    lambda c: c.pods[0]["spec"]["containers"][0].update(volumeDevices=[{"name": "device"}]),
    lambda c: c.pods[0]["spec"]["containers"][0].update(resources={"limits": {"nvidia.com/gpu": "1"}}),
    lambda c: c.pods[0]["spec"]["containers"][0].update(securityContext={"privileged": True}),
])
def test_vm_source_rejects_unsupported_final_pod_topology(mutation):
    client = source_client("verified-vm-class")
    mutation(client)
    result = create(client)
    assert result.error_code == "CAPABILITY_NOT_SUPPORTED"
    assert client.created == []


@pytest.mark.parametrize("mutation", [
    lambda c: c.source["metadata"].update(deletionTimestamp="now"),
    lambda c: c.source["metadata"].pop("uid"),
    lambda c: c.pods.clear(),
    lambda c: c.pods[0]["metadata"].update(deletionTimestamp="now"),
    lambda c: c.pods[0]["metadata"].pop("uid"),
    lambda c: c.pods[0]["metadata"]["ownerReferences"][0].update(uid="old-source-uid"),
    lambda c: c.pods[0]["metadata"].update(namespace="other-namespace"),
    lambda c: c.pods[0]["status"].update(phase="Failed"),
    lambda c: c.pods[0]["spec"].pop("nodeName"),
])
def test_source_identity_or_state_failure_submits_no_cr(mutation):
    client = source_client("verified-vm-class")
    mutation(client)
    result = create(client)
    assert result.state is SnapshotState.FAILED
    assert client.created == []


def test_source_read_failure_cannot_fall_back_to_rootfs():
    client = source_client()

    def unavailable(**kwargs):
        raise ApiException(status=503, reason="source unavailable")

    client.list_pods = unavailable
    result = create(client, SnapshotType.ROOTFS)
    assert result.state is SnapshotState.FAILED
    assert result.reason == "snapshot_source_inspect_failed"
    assert client.created == []


def test_source_read_bypasses_informer():
    client = source_client("verified-vm-class")
    reads = []
    original = client.get_custom_object

    def record(**kwargs):
        reads.append(kwargs)
        return original(**kwargs)

    client.get_custom_object = record
    create(client)
    source_reads = [r for r in reads if r["plural"] == "batchsandboxes"]
    assert source_reads and all(r.get("fresh") is True for r in source_reads)


def test_vm_source_with_no_configured_vm_class_is_rejected():
    client = source_client("verified-vm-class")
    result = KubernetesSnapshotRuntime(client, namespace="default", enable_vm_snapshot=True).create_snapshot(
        SNAPSHOT_ID, SANDBOX_ID, SnapshotCreateSpec(snapshot_type=SnapshotType.VM_SNAPSHOT),
    )
    assert result.error_code == "CAPABILITY_NOT_SUPPORTED"
    assert client.created == []


def test_source_reader_accepts_real_kubernetes_model_shapes():
    client = source_client("verified-vm-class")
    client.pods = [V1Pod(
        metadata=V1ObjectMeta(
            name="source-pod", namespace="default", uid="pod-uid",
            owner_references=[V1OwnerReference(
                api_version="sandbox.opensandbox.io/v1alpha1", kind="BatchSandbox",
                name=SANDBOX_ID, uid="source-uid", controller=True,
            )],
        ),
        spec=V1PodSpec(
            runtime_class_name="verified-vm-class", node_name="test-node",
            containers=[V1Container(name="sandbox", image="test/with-execd:1")],
        ),
        status=V1PodStatus(phase="Running", conditions=[V1PodCondition(type="Ready", status="True")]),
    )]
    assert create(client).state is SnapshotState.CREATING
    assert client.created[0]["spec"]["runtimeClassName"] == "verified-vm-class"


def pooled_client():
    client = source_client()
    client.source["spec"]["poolRef"] = "existing-pool"
    client.source["metadata"]["annotations"] = {
        "sandbox.opensandbox.io/alloc-status": '{"pods":["source-pod"]}',
    }
    client.objects["existing-pool"] = {"metadata": {
        "name": "existing-pool", "namespace": "default", "uid": "pool-uid",
    }}
    client.pods[0]["metadata"]["ownerReferences"][0].update(
        kind="Pool", name="existing-pool", uid="pool-uid",
    )
    return client


def test_rootfs_pool_uses_current_allocation_and_pool_uid():
    client = pooled_client()
    # An unrelated pool member must not affect this sandbox's admission.
    unrelated = deepcopy(client.pods[0])
    unrelated["metadata"]["name"] = "unallocated-pod"
    unrelated["spec"]["runtimeClassName"] = "verified-vm-class"
    client.pods.append(unrelated)
    create(client, SnapshotType.ROOTFS)
    assert len(client.created) == 1
    assert "policy" not in client.created[0]["spec"]


@pytest.mark.parametrize("mutation", [
    lambda c: c.source["metadata"]["annotations"].clear(),
    lambda c: c.source["metadata"]["annotations"].update({"sandbox.opensandbox.io/alloc-status": "invalid"}),
    lambda c: c.source["metadata"]["annotations"].update({"sandbox.opensandbox.io/alloc-status": '{"pods":["missing"]}'}),
    lambda c: c.pods[0]["metadata"]["ownerReferences"][0].update(uid="replaced-pool"),
    lambda c: c.pods[0]["spec"].update(runtimeClassName="verified-vm-class"),
])
def test_rootfs_pool_cannot_bypass_source_checks(mutation):
    client = pooled_client()
    mutation(client)
    assert create(client, SnapshotType.ROOTFS).state is SnapshotState.FAILED
    assert client.created == []


def test_legacy_source_cr_name_is_used_but_public_source_id_is_preserved():
    client = source_client("verified-vm-class")
    legacy_name = f"sandbox-{SANDBOX_ID}"
    client.source["metadata"]["name"] = legacy_name
    client.pods[0]["metadata"]["ownerReferences"][0]["name"] = legacy_name
    create(client)
    submitted = client.created[0]
    assert submitted["spec"]["sandboxName"] == legacy_name
    assert submitted["metadata"]["labels"]["opensandbox.io/source-sandbox-id"] == SANDBOX_ID
    current = KubernetesSnapshotRuntime(client, namespace="default").inspect_snapshot(SNAPSHOT_ID)
    assert current.source_sandbox_id == SANDBOX_ID


@pytest.mark.parametrize("change", ["runtime-class", "missing-source", "rootfs-to-vm"])
def test_existing_snapshot_must_match_source_runtime_and_policy(change):
    client = source_client("verified-vm-class")
    create(client)
    existing = client.objects[client.created[0]["metadata"]["name"]]
    requested_type = SnapshotType.VM_SNAPSHOT
    if change == "runtime-class":
        existing["spec"]["runtimeClassName"] = "different-vm-class"
    elif change == "missing-source":
        existing["spec"].pop("sandboxName")
    else:
        client.pods[0]["spec"]["runtimeClassName"] = None
        requested_type = SnapshotType.ROOTFS
    result = create(client, requested_type)
    assert result.state is SnapshotState.FAILED
    assert result.reason == "snapshot_runtime_conflict"


def test_vm_inspection_rejects_disagreeing_public_and_workload_source_ids():
    client = source_client("verified-vm-class")
    create(client)
    existing = client.objects[client.created[0]["metadata"]["name"]]
    existing["spec"]["sandboxName"] = "different-source"
    result = KubernetesSnapshotRuntime(client, namespace="default").inspect_snapshot(SNAPSHOT_ID)
    assert result.state is SnapshotState.FAILED
    assert result.error_code == "RUNTIME_INCOMPATIBLE"
