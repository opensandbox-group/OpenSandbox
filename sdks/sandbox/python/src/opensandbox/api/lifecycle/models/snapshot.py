#
# Copyright 2026 Alibaba Group Holding Ltd.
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
#

from __future__ import annotations

import datetime
from collections.abc import Mapping
from typing import TYPE_CHECKING, Any, TypeVar

from attrs import define as _attrs_define
from dateutil.parser import isoparse

from ..models.snapshot_snapshot_type import SnapshotSnapshotType
from ..types import UNSET, Unset

if TYPE_CHECKING:
    from ..models.snapshot_artifact import SnapshotArtifact
    from ..models.snapshot_runtime_fingerprint import SnapshotRuntimeFingerprint
    from ..models.snapshot_status import SnapshotStatus


T = TypeVar("T", bound="Snapshot")


@_attrs_define
class Snapshot:
    """Persistent point-in-time capture of a sandbox.

    Attributes:
        id (str): Unique snapshot identifier
        sandbox_id (str): Source sandbox identifier used to create this snapshot
        status (SnapshotStatus): Detailed snapshot status information with lifecycle state and transition details.
        created_at (datetime.datetime): Snapshot creation timestamp
        name (str | Unset): Optional human-readable snapshot name
        snapshot_type (SnapshotSnapshotType | Unset): Persisted snapshot representation echoed from the creation
            request. Omitted on legacy records created before this field
            existed; treat an omitted value as `Rootfs`.
        image (str | Unset): Snapshot image reference for restoring a sandbox from this snapshot
        artifact (SnapshotArtifact | Unset): Content-addressed VM checkpoint artifact produced by a `VMSnapshot`.
        runtime_fingerprint (SnapshotRuntimeFingerprint | Unset): Runtime fingerprint captured with a VM snapshot, used
            to reject
            restores onto incompatible runtimes before they start. Present
            only for `VMSnapshot` snapshots. Alpha compares the pinned
            runtime class name; later phases compare all fields.
             Example: {'runtimeClassName': 'kata-firecracker'}.
        runtime_class_name (str | Unset): Convenience echo of `runtimeFingerprint.runtimeClassName`: the
            runtime class used by the snapshot's source sandbox. Restores may
            pin this value explicitly on the new sandbox. Present only for
            `VMSnapshot` snapshots.
        team_id (str | Unset): E2B team ID associated with this snapshot
    """

    id: str
    sandbox_id: str
    status: SnapshotStatus
    created_at: datetime.datetime
    name: str | Unset = UNSET
    snapshot_type: SnapshotSnapshotType | Unset = UNSET
    image: str | Unset = UNSET
    artifact: SnapshotArtifact | Unset = UNSET
    runtime_fingerprint: SnapshotRuntimeFingerprint | Unset = UNSET
    runtime_class_name: str | Unset = UNSET
    team_id: str | Unset = UNSET

    def to_dict(self) -> dict[str, Any]:
        id = self.id

        sandbox_id = self.sandbox_id

        status = self.status.to_dict()

        created_at = self.created_at.isoformat()

        name = self.name

        snapshot_type: str | Unset = UNSET
        if not isinstance(self.snapshot_type, Unset):
            snapshot_type = self.snapshot_type.value

        image = self.image

        artifact: dict[str, Any] | Unset = UNSET
        if not isinstance(self.artifact, Unset):
            artifact = self.artifact.to_dict()

        runtime_fingerprint: dict[str, Any] | Unset = UNSET
        if not isinstance(self.runtime_fingerprint, Unset):
            runtime_fingerprint = self.runtime_fingerprint.to_dict()

        runtime_class_name = self.runtime_class_name

        team_id = self.team_id

        field_dict: dict[str, Any] = {}

        field_dict.update(
            {
                "id": id,
                "sandboxId": sandbox_id,
                "status": status,
                "createdAt": created_at,
            }
        )
        if name is not UNSET:
            field_dict["name"] = name
        if snapshot_type is not UNSET:
            field_dict["snapshotType"] = snapshot_type
        if image is not UNSET:
            field_dict["image"] = image
        if artifact is not UNSET:
            field_dict["artifact"] = artifact
        if runtime_fingerprint is not UNSET:
            field_dict["runtimeFingerprint"] = runtime_fingerprint
        if runtime_class_name is not UNSET:
            field_dict["runtimeClassName"] = runtime_class_name
        if team_id is not UNSET:
            field_dict["teamId"] = team_id

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        from ..models.snapshot_artifact import SnapshotArtifact
        from ..models.snapshot_runtime_fingerprint import SnapshotRuntimeFingerprint
        from ..models.snapshot_status import SnapshotStatus

        d = dict(src_dict)
        id = d.pop("id")

        sandbox_id = d.pop("sandboxId")

        status = SnapshotStatus.from_dict(d.pop("status"))

        created_at = isoparse(d.pop("createdAt"))

        name = d.pop("name", UNSET)

        _snapshot_type = d.pop("snapshotType", UNSET)
        snapshot_type: SnapshotSnapshotType | Unset
        if isinstance(_snapshot_type, Unset):
            snapshot_type = UNSET
        else:
            snapshot_type = SnapshotSnapshotType(_snapshot_type)

        image = d.pop("image", UNSET)

        _artifact = d.pop("artifact", UNSET)
        artifact: SnapshotArtifact | Unset
        if isinstance(_artifact, Unset):
            artifact = UNSET
        else:
            artifact = SnapshotArtifact.from_dict(_artifact)

        _runtime_fingerprint = d.pop("runtimeFingerprint", UNSET)
        runtime_fingerprint: SnapshotRuntimeFingerprint | Unset
        if isinstance(_runtime_fingerprint, Unset):
            runtime_fingerprint = UNSET
        else:
            runtime_fingerprint = SnapshotRuntimeFingerprint.from_dict(_runtime_fingerprint)

        runtime_class_name = d.pop("runtimeClassName", UNSET)

        team_id = d.pop("teamId", UNSET)

        snapshot = cls(
            id=id,
            sandbox_id=sandbox_id,
            status=status,
            created_at=created_at,
            name=name,
            snapshot_type=snapshot_type,
            image=image,
            artifact=artifact,
            runtime_fingerprint=runtime_fingerprint,
            runtime_class_name=runtime_class_name,
            team_id=team_id,
        )

        return snapshot
