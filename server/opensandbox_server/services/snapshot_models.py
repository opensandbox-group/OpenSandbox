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


@dataclass(frozen=True, slots=True)
class SnapshotCreateSource:
    """Source identity and image captured for replaying a snapshot submission."""

    uid: str
    image: str


_OPTIONAL_RESTORE_CONFIG_FIELDS = (
    "create_source",
    "manifest_ref",
    "artifact_digest",
    "fsb_snapshot_id",
    "pool_ref",
)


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
    backend: str | None = None
    # Source sandbox's per-sandbox limits, replayed on restore.
    limits: dict[str, str] | None = None
    # None denotes legacy/unknown configuration; {} is a captured empty env.
    runtime_envs: dict[str, str] | None = None
    execd_auth_enabled: bool = False
    # Persisted alongside captured source metadata while a submission can replay.
    create_source: SnapshotCreateSource | None = None
    # Published runtime manifest URI (immutable oci://...@sha256:... or native s3://...).
    manifest_ref: str | None = None
    # Hex-encoded sha256 digest of the published snapshot manifest document.
    artifact_digest: str | None = None
    # Fastlet-assigned snapshot pair ID (prefix of <id>_rootfs / <id>_snapfiles).
    fsb_snapshot_id: str | None = None
    # Source SandboxPool name owning the snapshot's registry credential scope.
    pool_ref: str | None = None

    def to_dict(self) -> dict[str, Any]:
        values = asdict(self)
        for key in _OPTIONAL_RESTORE_CONFIG_FIELDS:
            if values.get(key) is None:
                del values[key]
        return values

    @classmethod
    def from_dict(cls, values: Mapping[str, Any]) -> "SnapshotRestoreConfig":
        config = {item.name: values[item.name] for item in fields(cls) if item.name in values}
        if (source := config.get("create_source")) is not None:
            config["create_source"] = SnapshotCreateSource(uid=source["uid"], image=source["image"])
        return cls(**config)


@dataclass(slots=True)
class SnapshotStatusRecord:
    """
    Server-observed lifecycle status for a snapshot.
    """

    state: SnapshotState
    reason: str | None = None
    message: str | None = None
    last_transition_at: datetime | None = None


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
    # Artifact class: None means the default "full" (legacy rows and
    # explicit full requests persist identically); "rootfsOnly" is the only
    # persisted non-default value.
    mode: str | None = None
    restore_config: SnapshotRestoreConfig = field(default_factory=SnapshotRestoreConfig)
    status: SnapshotStatusRecord = field(
        default_factory=lambda: SnapshotStatusRecord(state=SnapshotState.CREATING)
    )
    created_at: datetime = field(default_factory=lambda: datetime.now(timezone.utc))
    updated_at: datetime = field(default_factory=lambda: datetime.now(timezone.utc))


__all__ = [
    "SnapshotCreateSource",
    "SnapshotState",
    "SnapshotRestoreConfig",
    "SnapshotStatusRecord",
    "SnapshotRecord",
]
