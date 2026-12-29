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
from attrs import field as _attrs_field

from ..models.snapshot_warm_mapping_state import SnapshotWarmMappingState
from ..types import UNSET, Unset

T = TypeVar("T", bound="SnapshotWarmMapping")


@_attrs_define
class SnapshotWarmMapping:
    """
    Attributes:
        node_name (str):
        state (SnapshotWarmMappingState):
        size_bytes (int): Total verified content bytes protected by the warm lease.
        cleanup_pending (bool):
        error_code (str | Unset):
        error_message (str | Unset):
    """

    node_name: str
    state: SnapshotWarmMappingState
    size_bytes: int
    cleanup_pending: bool
    error_code: str | Unset = UNSET
    error_message: str | Unset = UNSET
    additional_properties: dict[str, Any] = _attrs_field(init=False, factory=dict)

    def to_dict(self) -> dict[str, Any]:
        node_name = self.node_name

        state = self.state.value

        size_bytes = self.size_bytes

        cleanup_pending = self.cleanup_pending

        error_code = self.error_code

        error_message = self.error_message

        field_dict: dict[str, Any] = {}
        field_dict.update(self.additional_properties)
        field_dict.update(
            {
                "nodeName": node_name,
                "state": state,
                "sizeBytes": size_bytes,
                "cleanupPending": cleanup_pending,
            }
        )
        if error_code is not UNSET:
            field_dict["errorCode"] = error_code
        if error_message is not UNSET:
            field_dict["errorMessage"] = error_message

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        node_name = d.pop("nodeName")

        state = SnapshotWarmMappingState(d.pop("state"))

        size_bytes = d.pop("sizeBytes")

        cleanup_pending = d.pop("cleanupPending")

        error_code = d.pop("errorCode", UNSET)

        error_message = d.pop("errorMessage", UNSET)

        snapshot_warm_mapping = cls(
            node_name=node_name,
            state=state,
            size_bytes=size_bytes,
            cleanup_pending=cleanup_pending,
            error_code=error_code,
            error_message=error_message,
        )

        snapshot_warm_mapping.additional_properties = d
        return snapshot_warm_mapping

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
