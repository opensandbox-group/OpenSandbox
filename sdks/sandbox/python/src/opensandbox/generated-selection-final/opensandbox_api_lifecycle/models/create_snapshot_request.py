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

from collections.abc import Mapping
from typing import Any, TypeVar

from attrs import define as _attrs_define

from ..models.create_snapshot_request_snapshot_type import CreateSnapshotRequestSnapshotType
from ..types import UNSET, Unset

T = TypeVar("T", bound="CreateSnapshotRequest")


@_attrs_define
class CreateSnapshotRequest:
    """Optional settings for creating a sandbox snapshot.

    When `snapshotType` is omitted, the server selects the runtime's
    default representation: the Rootfs image-based path for standard
    runtimes, and an explicit request is required to opt into VM snapshots
    on runtimes that support them (OSEP-0015).

        Attributes:
            name (str | Unset): Optional human-readable snapshot name.
            snapshot_type (CreateSnapshotRequestSnapshotType | Unset): Persisted snapshot representation.

                - `Rootfs`: commit the sandbox filesystem into an OCI image
                  (synchronous; returns 201 with a terminal state).
                - `VMSnapshot`: capture full VM state including memory and devices
                  as a checkpoint artifact (asynchronous; returns 202 with
                  `status.state: "Creating"`, OSEP-0015).
    """

    name: str | Unset = UNSET
    snapshot_type: CreateSnapshotRequestSnapshotType | Unset = UNSET

    def to_dict(self) -> dict[str, Any]:
        name = self.name

        snapshot_type: str | Unset = UNSET
        if not isinstance(self.snapshot_type, Unset):
            snapshot_type = self.snapshot_type.value

        field_dict: dict[str, Any] = {}

        field_dict.update({})
        if name is not UNSET:
            field_dict["name"] = name
        if snapshot_type is not UNSET:
            field_dict["snapshotType"] = snapshot_type

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        name = d.pop("name", UNSET)

        _snapshot_type = d.pop("snapshotType", UNSET)
        snapshot_type: CreateSnapshotRequestSnapshotType | Unset
        if isinstance(_snapshot_type, Unset):
            snapshot_type = UNSET
        else:
            snapshot_type = CreateSnapshotRequestSnapshotType(_snapshot_type)

        create_snapshot_request = cls(
            name=name,
            snapshot_type=snapshot_type,
        )

        return create_snapshot_request
