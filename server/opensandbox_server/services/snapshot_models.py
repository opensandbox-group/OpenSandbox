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
Runtime-agnostic persistent models for server-managed snapshots.

These models define the server-side source of truth for snapshot metadata,
restore configuration, and lifecycle status. They are intentionally decoupled
from both API schemas and runtime-specific objects.
"""

from collections.abc import Mapping
from dataclasses import asdict, dataclass, field, fields
from datetime import datetime, timezone
from enum import Enum
from typing import Any


class SnapshotState(str, Enum):
    """
    Canonical server-side lifecycle states for persisted snapshots.
    """

    CREATING = "Creating"
    DELETING = "Deleting"
    READY = "Ready"
    FAILED = "Failed"


class SnapshotType(str, Enum):
    """The persisted snapshot representation and restore contract."""

    ROOTFS = "Rootfs"
    VM_SNAPSHOT = "VMSnapshot"


class SnapshotSubmissionPhase(str, Enum):
    SUBMITTING = "Submitting"
    BOUND = "Bound"


@dataclass(frozen=True, slots=True)
class SnapshotCreateSource:
    """Source identity and image captured for replaying a snapshot submission."""
    uid: str
    image: str


@dataclass(frozen=True, slots=True)
class SnapshotRestoreReference:
    """A live sandbox restore holding the snapshot artifact in use."""

    sandbox_id: str
    acquired_at: datetime


@dataclass(frozen=True, slots=True)
class SnapshotSubmission:
    """Durable intent saved before any runtime operation is submitted."""

    token: str
    runtime_name: str
    deadline: datetime
    phase: SnapshotSubmissionPhase = SnapshotSubmissionPhase.SUBMITTING


@dataclass(frozen=True, slots=True)
class SnapshotArtifact:
    """A content-addressed artifact produced by a VM snapshot runtime."""

    uri: str
    digest: str | None = None
    size_bytes: int | None = None


@dataclass(slots=True)
class SnapshotRestoreConfig:
    """
    Runtime-agnostic restore configuration for a snapshot.

    ``image`` is the artifact a sandbox restore creates from. ``backend`` is
    an optional marker naming the runtime that produced the snapshot (e.g.
    ``"fsb"``); create-time routing uses it to send snapshot restores to the
    owning backend. Absent means the default (pod/Docker) backend.
    """

    image: str | None = None
    team_id: str | None = None
    artifact: SnapshotArtifact | None = None
    runtime_fingerprint: dict[str, str] | None = None
    resources: dict[str, int] | None = None
    runtime_class_name: str | None = None
    runtime_uid: str | None = None
    runtime_generation: int | None = None
    backend: str | None = None
    limits: dict[str, str] | None = None
    runtime_envs: dict[str, str] | None = None
    execd_auth_enabled: bool = False
    create_source: SnapshotCreateSource | None = None
    manifest_ref: str | None = None
    artifact_digest: str | None = None
    fsb_snapshot_id: str | None = None
    pool_ref: str | None = None


@dataclass(slots=True)
class SnapshotStatusRecord:
    """
    Server-observed lifecycle status for a snapshot.
    """

    state: SnapshotState
    reason: str | None = None
    message: str | None = None
    error_code: str | None = None
    last_transition_at: datetime | None = None


@dataclass(frozen=True, slots=True)
class SnapshotVersion:
    """Observed metadata identity, separate from runtime CR identity."""

    uid: str
    revision: str


@dataclass(slots=True)
class SnapshotRecord:
    """
    Persisted snapshot resource managed by the lifecycle server.
    """

    id: str
    source_sandbox_id: str
    namespace: str | None = None
    name: str | None = None
    description: str | None = None
    snapshot_type: SnapshotType = SnapshotType.ROOTFS
    mode: str | None = None
    restore_config: SnapshotRestoreConfig = field(default_factory=SnapshotRestoreConfig)
    status: SnapshotStatusRecord = field(
        default_factory=lambda: SnapshotStatusRecord(state=SnapshotState.CREATING)
    )
    created_at: datetime = field(default_factory=datetime.utcnow)
    updated_at: datetime = field(default_factory=datetime.utcnow)
    metadata_version: SnapshotVersion | None = None
    submission: SnapshotSubmission | None = None
    active_restore_references: tuple[SnapshotRestoreReference, ...] = ()


__all__ = [
    "SnapshotCreateSource",
    "SnapshotState",
    "SnapshotType",
    "SnapshotArtifact",
    "SnapshotRestoreConfig",
    "SnapshotStatusRecord",
    "SnapshotRecord",
    "SnapshotVersion",
    "SnapshotSubmission",
    "SnapshotSubmissionPhase",
    "SnapshotRestoreReference",
]
