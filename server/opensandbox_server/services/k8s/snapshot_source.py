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

# Copyright 2026 Alibaba Group Holding Ltd.
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy at http://www.apache.org/licenses/LICENSE-2.0
"""Read-only snapshot source admission. This does not prove VM capability."""

from dataclasses import replace
import json
from typing import Any

from kubernetes.client import ApiClient

from opensandbox_server.services.snapshot_models import SnapshotType
from opensandbox_server.services.snapshot_runtime import SnapshotCreateSpec

GROUP = "sandbox.opensandbox.io"
VERSION = "v1alpha1"
BATCH_LABEL = "batch-sandbox.sandbox.opensandbox.io/name"
POOL_LABEL = "sandbox.opensandbox.io/pool-name"
ALLOC_ANNOTATION = "sandbox.opensandbox.io/alloc-status"


class UnsupportedSnapshotSource(ValueError):
    """Source identity, type or topology is not supported."""


def _require_current_metadata(metadata, namespace):
    if (
        not metadata.get("uid") or not metadata.get("name")
        or metadata.get("namespace") != namespace or metadata.get("deletionTimestamp")
    ):
        raise UnsupportedSnapshotSource("Snapshot source identity is missing or deleting.")


def _owned_by(pod, owner, kind):
    return any(
        ref.get("controller") is True and ref.get("kind") == kind
        and ref.get("apiVersion") == f"{GROUP}/{VERSION}"
        and ref.get("uid") == owner["uid"] and ref.get("name") == owner["name"]
        for ref in (pod.get("metadata", {}).get("ownerReferences") or [])
    )


def _validate_vm_topology(workload, pod):
    spec = workload.get("spec") or {}
    pod_spec = pod.get("spec") or {}
    containers = pod_spec.get("containers") or []
    if (
        spec.get("poolRef") or spec.get("replicas", 1) != 1 or spec.get("restoreFromSnapshot")
        or len(containers) != 1 or containers[0].get("name") != "sandbox"
        or any(pod_spec.get(key) for key in (
            "initContainers", "ephemeralContainers", "volumes", "hostNetwork", "hostPID", "hostIPC",
            "shareProcessNamespace",
        ))
        or containers[0].get("volumeMounts") or containers[0].get("volumeDevices")
        or (containers[0].get("securityContext") or {}).get("privileged")
        or any(
            name not in ("cpu", "memory", "ephemeral-storage")
            for quantities in (containers[0].get("resources") or {}).values()
            for name in (quantities or {})
        )
    ):
        raise UnsupportedSnapshotSource(
            "VM snapshot source requires one standalone container with preinstalled execd, "
            "without init/ephemeral containers, volumes, devices or shared namespaces."
        )


def inspect_snapshot_source(
    client, namespace: str, sandbox_id: str, requested: SnapshotCreateSpec,
    *, vm_runtime_class_name: str | None, rootfs_runtime_class_name: str | None,
) -> tuple[str, SnapshotCreateSpec]:
    """Return the actual workload name and source-bound spec, or reject.

    Exact configured class names classify a source only. In particular they
    must never be interpreted as a successful runtime capability/BOM probe.
    """
    def read(plural, name):
        return client.get_custom_object(
            group=GROUP, version=VERSION, namespace=namespace, plural=plural, name=name, fresh=True,
        )

    workload = read("batchsandboxes", sandbox_id)
    if workload is None and not sandbox_id.startswith("sandbox-"):
        workload = read("batchsandboxes", f"sandbox-{sandbox_id}")
    if not workload:
        raise UnsupportedSnapshotSource("Snapshot source BatchSandbox does not exist.")
    metadata = workload.get("metadata") or {}
    _require_current_metadata(metadata, namespace)
    source_name = metadata["name"]
    spec = workload.get("spec") or {}
    pool = spec.get("poolRef")
    owner, kind = metadata, "BatchSandbox"
    allocated = None
    if pool:
        if requested.snapshot_type is SnapshotType.VM_SNAPSHOT:
            raise UnsupportedSnapshotSource("VM snapshots of pool sources are not supported.")
        pool_cr = read("pools", pool)
        owner = (pool_cr or {}).get("metadata") or {}
        _require_current_metadata(owner, namespace)
        kind = "Pool"
        allocated = json.loads((metadata.get("annotations") or {}).get(ALLOC_ANNOTATION, "{}")).get("pods")
        if not isinstance(allocated, list) or not allocated or any(not isinstance(p, str) or not p for p in allocated):
            raise UnsupportedSnapshotSource("Snapshot source pool allocation is missing or invalid.")
        selector = f"{POOL_LABEL}={pool}"
    else:
        selector = f"{BATCH_LABEL}={source_name}"
    serializer = ApiClient()
    pods: list[dict[str, Any]] = []
    for observed in client.list_pods(namespace=namespace, label_selector=selector):
        pod = serializer.sanitize_for_serialization(observed)
        if not isinstance(pod, dict):
            raise UnsupportedSnapshotSource("Snapshot source Pod response has an invalid shape.")
        pods.append(pod)
    if allocated is not None:
        pods = [p for p in pods if p.get("metadata", {}).get("name") in allocated]
        if {p.get("metadata", {}).get("name") for p in pods} != set(allocated):
            raise UnsupportedSnapshotSource("Snapshot source pool allocation changed or is incomplete.")
    if not pods or (requested.snapshot_type is SnapshotType.VM_SNAPSHOT and len(pods) != 1):
        raise UnsupportedSnapshotSource("Snapshot source has no unique live VM Pod.")
    classes = set()
    for pod in pods:
        _require_current_metadata(pod.get("metadata") or {}, namespace)
        if not _owned_by(pod, owner, kind):
            raise UnsupportedSnapshotSource("Snapshot source Pod belongs to a different owner identity.")
        if (pod.get("status") or {}).get("phase") != "Running" or not (pod.get("spec") or {}).get("nodeName"):
            raise UnsupportedSnapshotSource("Snapshot source Pod is not Running on a node.")
        classes.add((pod.get("spec") or {}).get("runtimeClassName") or None)
    if len(classes) != 1:
        raise UnsupportedSnapshotSource("Snapshot source Pods have different runtime classes.")
    actual_class = classes.pop()
    if actual_class is not None and actual_class == vm_runtime_class_name:
        actual_type = SnapshotType.VM_SNAPSHOT
    elif actual_class is None or actual_class == rootfs_runtime_class_name:
        actual_type = SnapshotType.ROOTFS
    else:
        raise UnsupportedSnapshotSource("Snapshot source RuntimeClass is not classified by server configuration.")
    if requested.snapshot_type is not None and requested.snapshot_type is not actual_type:
        raise UnsupportedSnapshotSource("Requested snapshot type does not match the live source runtime.")
    requested = replace(requested, snapshot_type=actual_type)
    if actual_type is SnapshotType.VM_SNAPSHOT:
        if not any(
            condition.get("type") == "Ready" and condition.get("status") == "True"
            for condition in (pods[0].get("status") or {}).get("conditions") or []
        ):
            raise UnsupportedSnapshotSource("VM snapshot source Pod is not Ready.")
        if requested.runtime_class_name and requested.runtime_class_name != actual_class:
            raise UnsupportedSnapshotSource("Requested runtime class does not match the live VM source.")
        _validate_vm_topology(workload, pods[0])
        requested = replace(requested, runtime_class_name=actual_class)
    return source_name, requested
