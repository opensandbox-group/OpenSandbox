#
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
#

from __future__ import annotations

from collections.abc import Mapping
from typing import TYPE_CHECKING, Any, TypeVar, cast

from attrs import define as _attrs_define
from attrs import field as _attrs_field

if TYPE_CHECKING:
    from ..models.workspace_volume_labels import WorkspaceVolumeLabels


T = TypeVar("T", bound="WorkspaceVolumeDetail")


@_attrs_define
class WorkspaceVolumeDetail:
    """
    Attributes:
        claim_name (str):
        uid (str):
        volume_name (None | str): Bound PV name on Kubernetes or named volume on Docker.
        phase (str): Kubernetes PVC phase or Bound on Docker.
        deletion_pending (bool):
        labels (WorkspaceVolumeLabels):
        sandbox_ids (list[str]): Caller-visible sandbox references, including workloads without running Pods.
    """

    claim_name: str
    uid: str
    volume_name: None | str
    phase: str
    deletion_pending: bool
    labels: WorkspaceVolumeLabels
    sandbox_ids: list[str]
    additional_properties: dict[str, Any] = _attrs_field(init=False, factory=dict)

    def to_dict(self) -> dict[str, Any]:
        claim_name = self.claim_name

        uid = self.uid

        volume_name: None | str
        volume_name = self.volume_name

        phase = self.phase

        deletion_pending = self.deletion_pending

        labels = self.labels.to_dict()

        sandbox_ids = self.sandbox_ids

        field_dict: dict[str, Any] = {}
        field_dict.update(self.additional_properties)
        field_dict.update(
            {
                "claimName": claim_name,
                "uid": uid,
                "volumeName": volume_name,
                "phase": phase,
                "deletionPending": deletion_pending,
                "labels": labels,
                "sandboxIds": sandbox_ids,
            }
        )

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        from ..models.workspace_volume_labels import WorkspaceVolumeLabels

        d = dict(src_dict)
        claim_name = d.pop("claimName")

        uid = d.pop("uid")

        def _parse_volume_name(data: object) -> None | str:
            if data is None:
                return data
            return cast(None | str, data)

        volume_name = _parse_volume_name(d.pop("volumeName"))

        phase = d.pop("phase")

        deletion_pending = d.pop("deletionPending")

        labels = WorkspaceVolumeLabels.from_dict(d.pop("labels"))

        sandbox_ids = cast(list[str], d.pop("sandboxIds"))

        workspace_volume_detail = cls(
            claim_name=claim_name,
            uid=uid,
            volume_name=volume_name,
            phase=phase,
            deletion_pending=deletion_pending,
            labels=labels,
            sandbox_ids=sandbox_ids,
        )

        workspace_volume_detail.additional_properties = d
        return workspace_volume_detail

    @property
    def additional_keys(self) -> list[str]:
        return list(self.additional_properties.keys())

    def __getitem__(self, key: str) -> Any:
        return self.additional_properties[key]

    def __setitem__(self, key: str, value: Any) -> None:
        self.additional_properties[key] = value

    def __delitem__(self, key: str) -> None:
        del self.additional_properties[key]

    def __contains__(self, key: str) -> bool:
        return key in self.additional_properties
