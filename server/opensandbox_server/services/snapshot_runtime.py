# Copyright 2025 The OpenSandbox Authors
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

"""
Runtime-facing snapshot creation interfaces.

The server owns snapshot resources and lifecycle persistence. Runtime
implementations are responsible for performing concrete snapshot operations and
reporting whether snapshot creation is supported for the active backend.
"""

from __future__ import annotations

from dataclasses import dataclass
import inspect
from typing import Optional, Protocol

from opensandbox_server.services.snapshot_models import SnapshotArtifact, SnapshotState, SnapshotType


class SnapshotRuntimeUnavailable(RuntimeError):
    """The runtime backend could not complete an operation reliably."""


class SnapshotRuntimeIdentityConflict(RuntimeError):
    """The runtime object no longer matches the persisted snapshot identity."""


@dataclass(frozen=True)
class SnapshotSubmissionIdentity:
    metadata_uid: str
    token: str
    runtime_name: str


@dataclass(frozen=True)
class SnapshotCreateSpec:
    """
    Type-aware creation parameters for a snapshot.

    ``snapshot_type`` selects the persisted representation (Rootfs image vs VM
    checkpoint artifact). ``None`` keeps the OSEP-0015 auto-selection contract:
    the Kubernetes runtime classifies the live source before submitting a CR.
    ``runtime_class_name`` is only meaningful for the VM track and is echoed
    into the SandboxSnapshot CR spec.
    """

    snapshot_type: SnapshotType | None = None
    runtime_class_name: Optional[str] = None
    submission_identity: SnapshotSubmissionIdentity | None = None


@dataclass(frozen=True)
class SnapshotRuntimeStatus:
    state: SnapshotState
    # The Kubernetes runtime may resolve an omitted request type from the
    # source Pod's live RuntimeClass. Other runtimes leave this unset.
    snapshot_type: SnapshotType | None = None
    image: Optional[str] = None
    team_id: Optional[str] = None
    reason: Optional[str] = None
    message: Optional[str] = None
    error_code: Optional[str] = None
    artifact: Optional[SnapshotArtifact] = None
    runtime_fingerprint: Optional[dict[str, str]] = None
    resources: Optional[dict[str, int]] = None
    runtime_class_name: Optional[str] = None
    source_sandbox_id: Optional[str] = None
    runtime_uid: Optional[str] = None
    runtime_generation: Optional[int] = None
    submission_metadata_uid: str | None = None
    submission_token: str | None = None


class SnapshotRuntime(Protocol):
    def supports_create_snapshot(self) -> bool:
        """
        Whether this runtime supports creating snapshots.
        """
        ...

    def create_snapshot_unsupported_message(self) -> str:
        """
        Human-readable message used when snapshot creation is unsupported.
        """
        ...

    def create_snapshot(
        self,
        snapshot_id: str,
        sandbox_id: str,
        spec: Optional[SnapshotCreateSpec] = None,
    ) -> Optional[SnapshotRuntimeStatus]:
        """
        Create a snapshot for a sandbox and return the runtime status.

        Rootfs runtimes return a terminal status synchronously. VM snapshot
        runtimes may return a non-terminal (Creating) status after submitting
        the work; the server reconciles terminal state separately.
        """
        ...

    def get_snapshot_status(self, snapshot_id: str) -> Optional[SnapshotRuntimeStatus]:
        """
        Return the most recent runtime view for a snapshot if known.
        """
        ...

    def delete_snapshot(self, snapshot_id: str, image: Optional[str] = None) -> bool | None:
        """
        Delete runtime-managed artifacts. False means deletion is still pending;
        None preserves the synchronous contract of existing runtimes.
        """
        ...

        ``source_sandbox_id`` identifies the owning backend for composite
        dispatch; runtimes that serve one backend only ignore it.
        """
        ...

    def inspect_snapshot(
        self,
        snapshot_id: str,
        image: Optional[str] = None,
        *,
        namespace: str | None = None,
        source_sandbox_id: str | None = None,
    ) -> SnapshotRuntimeStatus:
        """
        Inspect runtime-managed artifacts for startup recovery.
        """
        ...


class NoopSnapshotRuntime:
    """
    Placeholder runtime used when snapshot execution is not yet wired.
    """

    def supports_create_snapshot(self) -> bool:
        return False

    def supports_synchronous_create(self) -> bool:
        return False

    def create_snapshot_unsupported_message(self) -> str:
        return "Snapshot management is not implemented for this runtime."

    def preflight_create_snapshot(
        self,
        sandbox_id: str,
        *,
        namespace: str | None = None,
        mode: str | None = None,
    ) -> None:
        raise SnapshotRuntimeUnsupportedError(
            self.create_snapshot_unsupported_message()
        )

    def create_snapshot(
        self,
        snapshot_id: str,
        sandbox_id: str,
        spec: Optional[SnapshotCreateSpec] = None,
    ) -> Optional[SnapshotRuntimeStatus]:
        raise NotImplementedError(self.create_snapshot_unsupported_message())

    def get_snapshot_status(self, snapshot_id: str) -> Optional[SnapshotRuntimeStatus]:
        return None

    def delete_snapshot(
        self,
        snapshot_id: str,
        image: Optional[str] = None,
        *,
        namespace: str | None = None,
        source_sandbox_id: str | None = None,
        restore_config: Optional[SnapshotRestoreConfig] = None,
    ) -> None:
        del snapshot_id, image, namespace, source_sandbox_id, restore_config
        return None

    def inspect_snapshot(
        self,
        snapshot_id: str,
        image: Optional[str] = None,
        *,
        namespace: str | None = None,
        source_sandbox_id: str | None = None,
    ) -> SnapshotRuntimeStatus:
        return SnapshotRuntimeStatus(
            state=SnapshotState.FAILED,
            reason="snapshot_recovery_not_supported",
            message="Snapshot recovery is not implemented for this runtime.",
        )


__all__ = [
    "SNAPSHOT_CREATE_CONFLICT_REASON",
    "SNAPSHOT_PUBLISHING_REASON",
    "SnapshotRuntime",
    "SnapshotCreateSpec",
    "SnapshotRuntimeStatus",
    "SnapshotRuntimeUnsupportedError",
    "NoopSnapshotRuntime",
    "SnapshotRuntimeIdentityConflict",
    "SnapshotRuntimeUnavailable",
]
