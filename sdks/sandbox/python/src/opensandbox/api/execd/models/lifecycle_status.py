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
from typing import TYPE_CHECKING, Any, TypeVar

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

if TYPE_CHECKING:
    from ..models.lifecycle_hook_status import LifecycleHookStatus
    from ..models.lifecycle_startup_status import LifecycleStartupStatus
    from ..models.periodic_lifecycle_hook_status import PeriodicLifecycleHookStatus


T = TypeVar("T", bound="LifecycleStatus")


@_attrs_define
class LifecycleStatus:
    """
    Attributes:
        startup (LifecycleStartupStatus):
        pre_start (LifecycleHookStatus | Unset): Most recent finished run of a hook; omitted for `preStart` until it has
            finished
        periodic (list[PeriodicLifecycleHookStatus] | Unset): Active periodic hooks in their configured order; omitted
            when there are none
    """

    startup: LifecycleStartupStatus
    pre_start: LifecycleHookStatus | Unset = UNSET
    periodic: list[PeriodicLifecycleHookStatus] | Unset = UNSET
    additional_properties: dict[str, Any] = _attrs_field(init=False, factory=dict)

    def to_dict(self) -> dict[str, Any]:
        startup = self.startup.to_dict()

        pre_start: dict[str, Any] | Unset = UNSET
        if not isinstance(self.pre_start, Unset):
            pre_start = self.pre_start.to_dict()

        periodic: list[dict[str, Any]] | Unset = UNSET
        if not isinstance(self.periodic, Unset):
            periodic = []
            for periodic_item_data in self.periodic:
                periodic_item = periodic_item_data.to_dict()
                periodic.append(periodic_item)

        field_dict: dict[str, Any] = {}
        field_dict.update(self.additional_properties)
        field_dict.update(
            {
                "startup": startup,
            }
        )
        if pre_start is not UNSET:
            field_dict["preStart"] = pre_start
        if periodic is not UNSET:
            field_dict["periodic"] = periodic

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        from ..models.lifecycle_hook_status import LifecycleHookStatus
        from ..models.lifecycle_startup_status import LifecycleStartupStatus
        from ..models.periodic_lifecycle_hook_status import PeriodicLifecycleHookStatus

        d = dict(src_dict)
        startup = LifecycleStartupStatus.from_dict(d.pop("startup"))

        _pre_start = d.pop("preStart", UNSET)
        pre_start: LifecycleHookStatus | Unset
        if isinstance(_pre_start, Unset):
            pre_start = UNSET
        else:
            pre_start = LifecycleHookStatus.from_dict(_pre_start)

        _periodic = d.pop("periodic", UNSET)
        periodic: list[PeriodicLifecycleHookStatus] | Unset = UNSET
        if _periodic is not UNSET:
            periodic = []
            for periodic_item_data in _periodic:
                periodic_item = PeriodicLifecycleHookStatus.from_dict(periodic_item_data)

                periodic.append(periodic_item)

        lifecycle_status = cls(
            startup=startup,
            pre_start=pre_start,
            periodic=periodic,
        )

        lifecycle_status.additional_properties = d
        return lifecycle_status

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
