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

"""Kubernetes public warm admission with immutable source pins and owned retries."""

from hashlib import sha256
import re

from kubernetes.client import ApiException

from opensandbox_server.api.schema import SnapshotWarmMapping, SnapshotWarmResponse
from opensandbox_server.services.snapshot_warm import warm_error
from opensandbox_server.services.k8s.snapshot_runtime import (
    _GROUP,
    _VERSION,
    build_public_snapshot_name,
    PUBLIC_SNAPSHOT_ID_LABEL,
    PUBLIC_SNAPSHOT_SCOPE_LABEL,
    PUBLIC_SNAPSHOT_SCOPE_VALUE,
    PUBLIC_SNAPSHOT_SOURCE_SANDBOX_ID_LABEL,
    SUBMISSION_METADATA_UID_ANNOTATION,
    SUBMISSION_TOKEN_ANNOTATION,
)

UID_PIN = "sandbox.opensandbox.io/warm-snapshot-uid"
GEN_PIN = "sandbox.opensandbox.io/warm-snapshot-generation"
FINALIZER = "sandbox.opensandbox.io/warm-consumer"
PLURAL = "warmmappings"


class KubernetesSnapshotWarm:
    def __init__(self, runtime):
        self.runtime = runtime
        self.client = runtime._k8s_client
        self.namespace = runtime._namespace

    def source(self, record):
        if not self.runtime._enable_vm_snapshot:
            warm_error(501, "CAPABILITY_NOT_SUPPORTED", "VM snapshots are disabled on this server.")
        source = self.runtime._get_snapshot_cr(build_public_snapshot_name(record.id))
        if source is None:
            warm_error(409, "SNAPSHOT::NOT_READY", "Bound runtime snapshot is unavailable.")
        meta = source.get("metadata") or {}
        spec = source.get("spec") or {}
        state = source.get("status") or {}
        labels = meta.get("labels") or {}
        config = record.restore_config
        if (
            meta.get("name") != build_public_snapshot_name(record.id)
            or meta.get("namespace") != self.namespace
            or meta.get("uid") != config.runtime_uid
            or meta.get("generation") != config.runtime_generation
            or labels.get(PUBLIC_SNAPSHOT_ID_LABEL) != record.id
            or labels.get(PUBLIC_SNAPSHOT_SCOPE_LABEL) != PUBLIC_SNAPSHOT_SCOPE_VALUE
            or labels.get(PUBLIC_SNAPSHOT_SOURCE_SANDBOX_ID_LABEL) != record.source_sandbox_id
            or spec.get("sandboxName")
            not in (record.source_sandbox_id, f"sandbox-{record.source_sandbox_id}")
            or spec.get("runtimeClassName") != config.runtime_class_name
        ):
            warm_error(
                409,
                "SNAPSHOT::IDENTITY_CONFLICT",
                "Runtime snapshot differs from the public metadata binding.",
            )
        if (
            config.artifact is None
            or not re.fullmatch(r"sha256:[0-9a-f]{64}", config.artifact.digest or "")
            or type(config.artifact.size_bytes) is not int
            or config.artifact.size_bytes <= 0
            or not re.fullmatch(r"sha256:[0-9a-f]{64}", state.get("restoreManifestDigest") or "")
            or state.get("runtimeFingerprint") != config.runtime_fingerprint
            or state.get("resources") != config.resources
        ):
            warm_error(
                409,
                "SNAPSHOT::NOT_READY",
                "Snapshot artifact or frozen runtime evidence is incomplete or changed.",
            )
        if record.submission is not None:
            annotations = meta.get("annotations") or {}
            if (
                record.metadata_version is None
                or annotations.get(SUBMISSION_METADATA_UID_ANNOTATION)
                != record.metadata_version.uid
                or annotations.get(SUBMISSION_TOKEN_ANNOTATION) != record.submission.token
            ):
                warm_error(
                    409,
                    "SNAPSHOT::IDENTITY_CONFLICT",
                    "Runtime snapshot has a different submission owner.",
                )
        if (
            meta.get("deletionTimestamp")
            or spec.get("policy", {}).get("type") != "VMSnapshot"
            or state.get("phase") != "Succeed"
            or state.get("observedGeneration") != meta.get("generation")
            or not state.get("sourceNodeName")
            or not state.get("restoreManifestDigest")
            or config.artifact is None
            or state.get("archiveSha256") != config.artifact.digest
            or state.get("artifactSizeBytes") != config.artifact.size_bytes
            or state.get("artifactUri") != config.artifact.uri
        ):
            warm_error(
                409,
                "SNAPSHOT::NOT_READY",
                "Prewarming requires the original complete Ready VMSnapshot.",
            )
        return source

    def targets(self, request):
        if request.target_nodes is None and request.node_selector is None:
            warm_error(
                400,
                "SNAPSHOT::INVALID_WARM_TARGET",
                "Provide targetNodes or nodeSelector as required by OSEP-0015.",
            )
        core = self.client.get_core_v1_api()
        if request.node_selector is not None:
            selector = ",".join(
                f"{key}={value}" for key, value in sorted(request.node_selector.items())
            )
            nodes = core.list_node(label_selector=selector, _request_timeout=(5, 30)).items
        else:
            names = request.target_nodes or []
            nodes = []
            for name in names:
                try:
                    nodes.append(core.read_node(name, _request_timeout=(5, 30)))
                except ApiException as exc:
                    if exc.status != 404:
                        raise
                    warm_error(
                        400, "SNAPSHOT::INVALID_WARM_TARGET", "A requested node does not exist."
                    )
        if not nodes:
            warm_error(400, "SNAPSHOT::INVALID_WARM_TARGET", "The selection matched no nodes.")
        names = []
        for node in nodes:
            labels = node.metadata.labels or {}
            # The recorded source node is provenance only: every Ready
            # kata-firecracker pool node may hold the shared artifacts.
            if (
                node.metadata.deletion_timestamp
                or labels.get("opensandbox.io/runtime") != "kata-firecracker"
                or not any(
                    c.type == "Ready" and c.status == "True"
                    for c in (getattr(node.status, "conditions", None) or [])
                )
            ):
                warm_error(
                    400,
                    "SNAPSHOT::INVALID_WARM_TARGET",
                    "Every target must be a Ready kata-firecracker pool node.",
                )
            names.append(node.metadata.name)
        return sorted(set(names))

    def body(self, record, source, node):
        uid, generation = source["metadata"]["uid"], source["metadata"]["generation"]
        suffix = sha256(f"{uid}/{generation}/{node}".encode()).hexdigest()[:24]
        return {
            "apiVersion": f"{_GROUP}/{_VERSION}",
            "kind": "WarmMapping",
            "metadata": {
                "name": f"warm-{record.id.replace('-', '')}-{suffix}",
                "namespace": self.namespace,
                "labels": {
                    PUBLIC_SNAPSHOT_ID_LABEL: record.id,
                    PUBLIC_SNAPSHOT_SCOPE_LABEL: PUBLIC_SNAPSHOT_SCOPE_VALUE,
                },
                "annotations": {UID_PIN: uid, GEN_PIN: str(generation)},
                "finalizers": [FINALIZER],
                "ownerReferences": [
                    {
                        "apiVersion": f"{_GROUP}/{_VERSION}",
                        "kind": "SandboxSnapshot",
                        "name": source["metadata"]["name"],
                        "uid": uid,
                    }
                ],
            },
            "spec": {"snapshotName": source["metadata"]["name"], "nodeName": node},
        }

    def same_request(self, item, body):
        meta, wanted = item.get("metadata") or {}, body["metadata"]
        annotations = meta.get("annotations") or {}
        return (
            meta.get("name") == wanted["name"]
            and meta.get("namespace") == self.namespace
            and bool(meta.get("uid"))
            and bool(meta.get("resourceVersion"))
            and type(meta.get("generation")) is int
            and meta["generation"] > 0
            and item.get("spec") == body["spec"]
            and all((meta.get("labels") or {}).get(k) == v for k, v in wanted["labels"].items())
            and all(annotations.get(k) == v for k, v in wanted["annotations"].items())
            and any(
                owner.get("uid") == wanted["ownerReferences"][0]["uid"]
                and owner.get("name") == body["spec"]["snapshotName"]
                and owner.get("kind") == "SandboxSnapshot"
                and owner.get("apiVersion") == f"{_GROUP}/{_VERSION}"
                for owner in meta.get("ownerReferences", [])
            )
        )

    def get_mapping(self, name):
        return self.client.get_custom_object(
            group=_GROUP,
            version=_VERSION,
            namespace=self.namespace,
            plural=PLURAL,
            name=name,
            fresh=True,
        )

    def post(self, record, request):
        source = self.source(record)
        nodes = self.targets(request)  # Entire selection validated before any mutation.
        bodies = [self.body(record, source, node) for node in nodes]
        # Validate pre-existing identities for the whole request before creating or deleting.
        existing = [self.get_mapping(body["metadata"]["name"]) for body in bodies]
        for item, body in zip(existing, bodies):
            if item is not None and not self.same_request(item, body):
                warm_error(
                    409,
                    "SNAPSHOT::WARM_CONFLICT",
                    "An existing mapping has a different immutable request owner.",
                )
        latest = self.source(record)
        if latest["status"] != source["status"] or latest["spec"] != source["spec"]:
            warm_error(
                409, "SNAPSHOT::WARM_CONFLICT", "Source snapshot changed during admission; retry."
            )
        result = []
        for item, body in zip(existing, bodies):
            if item is None:
                try:
                    item = self.client.create_custom_object(
                        group=_GROUP,
                        version=_VERSION,
                        namespace=self.namespace,
                        plural=PLURAL,
                        body=body,
                    )
                except ApiException as exc:
                    if exc.status != 409:
                        raise
                    item = self.get_mapping(body["metadata"]["name"])
                if item is None or not self.same_request(item, body):
                    warm_error(
                        409,
                        "SNAPSHOT::WARM_CONFLICT",
                        "Concurrent mapping creation has a different owner.",
                    )
            meta = item["metadata"]
            if meta.get("deletionTimestamp"):
                warm_error(
                    409,
                    "SNAPSHOT::WARM_CLEANUP_PENDING",
                    "Mapping deletion is pending; retry after owned cleanup.",
                )
            if FINALIZER not in meta.get("finalizers", []):
                warm_error(
                    409,
                    "SNAPSHOT::WARM_CONFLICT",
                    "Mapping lacks its persisted consumer protection.",
                )
            if (item.get("status") or {}).get("phase") == "Failed":
                try:
                    self.client.delete_custom_object(
                        group=_GROUP,
                        version=_VERSION,
                        namespace=self.namespace,
                        plural=PLURAL,
                        name=meta["name"],
                        preconditions={
                            "uid": meta["uid"],
                            "resourceVersion": meta["resourceVersion"],
                        },
                    )
                except ApiException as exc:
                    if exc.status not in (404, 409):
                        raise
                warm_error(
                    409,
                    "SNAPSHOT::WARM_CLEANUP_PENDING",
                    "Failed attempt cleanup requested; retry after mapping deletion.",
                )
            result.append(self.project(item, record, source))
        return SnapshotWarmResponse(mappings=result)

    def get(self, record):
        source = self.source(record)
        response = self.client.get_custom_objects_api().list_namespaced_custom_object(
            group=_GROUP,
            version=_VERSION,
            namespace=self.namespace,
            plural=PLURAL,
            label_selector=f"{PUBLIC_SNAPSHOT_ID_LABEL}={record.id},{PUBLIC_SNAPSHOT_SCOPE_LABEL}={PUBLIC_SNAPSHOT_SCOPE_VALUE}",
            _request_timeout=(5, 30),
        )
        result = []
        for item in response.get("items", []):
            labels = (item.get("metadata") or {}).get("labels") or {}
            if (
                labels.get(PUBLIC_SNAPSHOT_ID_LABEL) == record.id
                and labels.get(PUBLIC_SNAPSHOT_SCOPE_LABEL) == PUBLIC_SNAPSHOT_SCOPE_VALUE
            ):
                result.append(self.project(item, record, source))
        return SnapshotWarmResponse(mappings=sorted(result, key=lambda m: m.node_name))

    def project(self, item, record, source):
        meta, state = item.get("metadata") or {}, item.get("status") or {}
        node = (item.get("spec") or {}).get("nodeName") or ""
        phase = state.get("phase") or "Pending"
        code, message = state.get("errorCode"), state.get("errorMessage")
        expected = self.body(record, source, node)
        if not self.same_request(item, expected):
            phase, code, message = (
                "Failed",
                "WARM_IDENTITY_CONFLICT",
                "Mapping does not match the current snapshot identity.",
            )
        elif meta.get("deletionTimestamp"):
            phase, code, message = "Failed", "WARM_DELETING", "Owned mapping cleanup is pending."
        elif phase == "Ready":
            s = source["status"]
            expected_binding = {
                "snapshotName": source["metadata"]["name"],
                "snapshotUID": source["metadata"]["uid"],
                "snapshotGeneration": source["metadata"]["generation"],
                "sourceNodeName": s["sourceNodeName"],
                "runtimeClassName": source["spec"]["runtimeClassName"],
                "manifestDigest": s["restoreManifestDigest"],
                "artifactDigest": s["archiveSha256"],
                "artifactSizeBytes": s["artifactSizeBytes"],
            }
            if (
                state.get("observedGeneration") != meta.get("generation")
                or state.get("operationGeneration") != meta.get("generation")
                or state.get("binding") != expected_binding
                or state.get("nodeName") != node
                or state.get("cleanupPending")
                or not state.get("operationID")
                or not state.get("imageRef")
                or not state.get("leaseID")
                or not state.get("completionTime")
                or not state.get("agentPodUID")
                or type(state.get("sizeBytes")) is not int
                or state.get("sizeBytes", 0) <= 0
                or FINALIZER not in meta.get("finalizers", [])
            ):
                phase, code, message = (
                    "Failed",
                    "WARM_STALE_STATUS",
                    "Ready observation is stale or incomplete.",
                )
        if phase not in ("Pending", "Ready", "Failed"):
            phase, code, message = "Failed", "WARM_INVALID_STATUS", "Mapping has an unknown state."
        size = state.get("sizeBytes", 0)
        if type(size) is not int or size < 0:
            size = 0
        return SnapshotWarmMapping(
            nodeName=node,
            state=phase,
            sizeBytes=size,
            cleanupPending=bool(state.get("cleanupPending") or meta.get("deletionTimestamp")),
            errorCode=code or None,
            errorMessage=message or None,
        )
