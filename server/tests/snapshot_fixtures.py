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

"""Synthetic VM metadata for control-plane tests, never live runtime evidence."""

from opensandbox_server.services.snapshot_models import SnapshotArtifact, SnapshotRestoreConfig
from opensandbox_server.services.snapshot_runtime import SnapshotRuntimeStatus

VM_FINGERPRINT = {
    "runtimeClassName": "kata-firecracker",
    "kataCommit": "approved-bom-1",
    "kataPatchSetDigest": "sha256:" + "a" * 64,
    "firecrackerVersion": "1.12.1",
    "guestKernelDigest": "sha256:" + "b" * 64,
    "guestRootfsDigest": "sha256:" + "c" * 64,
    "kataAgentDigest": "sha256:" + "d" * 64,
    "containerdVersion": "test-runtime",
    "runtimeConfigDigest": "sha256:" + "e" * 64,
    "cpuFeatureSet": "test-cpu-features",
}


def vm_restore_config() -> SnapshotRestoreConfig:
    return SnapshotRestoreConfig(
        artifact=SnapshotArtifact(uri="s3://test/snapshot.tar", digest="sha256:" + "f" * 64, size_bytes=1024),
        runtime_fingerprint=dict(VM_FINGERPRINT),
        resources={"cpu": 2000, "memory": 4096},
        runtime_class_name="kata-firecracker",
        runtime_uid="synthetic-cr-uid", runtime_generation=1,
    )


def status_from_record(record):
    """Use only when a unit test substitutes the external CR status reader."""
    config = record.restore_config
    return SnapshotRuntimeStatus(
        state=record.status.state, artifact=config.artifact, resources=config.resources,
        runtime_fingerprint=config.runtime_fingerprint, runtime_class_name=config.runtime_class_name,
        source_sandbox_id=record.source_sandbox_id,
        runtime_uid=config.runtime_uid, runtime_generation=config.runtime_generation,
    )


def vm_snapshot_cr(record):
    config = record.restore_config
    return {
        "metadata": {"uid": config.runtime_uid, "generation": config.runtime_generation, "resourceVersion": "1", "labels": {
            "opensandbox.io/snapshot-id": record.id,
            "opensandbox.io/source-sandbox-id": record.source_sandbox_id,
        }},
        "spec": {"policy": {"type": "VMSnapshot"}, "sandboxName": record.source_sandbox_id,
                 "runtimeClassName": config.runtime_class_name},
        "status": {
            "phase": "Succeed", "observedGeneration": 1,
            "artifactUri": config.artifact.uri, "archiveSha256": config.artifact.digest,
            "artifactSizeBytes": config.artifact.size_bytes,
            "runtimeFingerprint": config.runtime_fingerprint, "resources": config.resources,
        },
    }
