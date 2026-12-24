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
    from ..models.lifecycle_hook import LifecycleHook
    from ..models.periodic_lifecycle_hook import PeriodicLifecycleHook


T = TypeVar("T", bound="LifecycleConfig")


@_attrs_define
class LifecycleConfig:
    """Lifecycle config of the sandbox; an omitted hook is not configured

    Attributes:
        version (int | Unset): Config version; the current version when omitted Example: 1.
        pre_start (LifecycleHook | Unset):
        pre_pause (LifecycleHook | Unset):
        post_resume (LifecycleHook | Unset):
        pre_terminate (LifecycleHook | Unset):
        periodic (list[PeriodicLifecycleHook] | Unset): Hooks that run on a schedule while the sandbox runs
    """

    version: int | Unset = UNSET
    pre_start: LifecycleHook | Unset = UNSET
    pre_pause: LifecycleHook | Unset = UNSET
    post_resume: LifecycleHook | Unset = UNSET
    pre_terminate: LifecycleHook | Unset = UNSET
    periodic: list[PeriodicLifecycleHook] | Unset = UNSET
    additional_properties: dict[str, Any] = _attrs_field(init=False, factory=dict)

    def to_dict(self) -> dict[str, Any]:
        version = self.version

        pre_start: dict[str, Any] | Unset = UNSET
        if not isinstance(self.pre_start, Unset):
            pre_start = self.pre_start.to_dict()

        pre_pause: dict[str, Any] | Unset = UNSET
        if not isinstance(self.pre_pause, Unset):
            pre_pause = self.pre_pause.to_dict()

        post_resume: dict[str, Any] | Unset = UNSET
        if not isinstance(self.post_resume, Unset):
            post_resume = self.post_resume.to_dict()

        pre_terminate: dict[str, Any] | Unset = UNSET
        if not isinstance(self.pre_terminate, Unset):
            pre_terminate = self.pre_terminate.to_dict()

        periodic: list[dict[str, Any]] | Unset = UNSET
        if not isinstance(self.periodic, Unset):
            periodic = []
            for periodic_item_data in self.periodic:
                periodic_item = periodic_item_data.to_dict()
                periodic.append(periodic_item)

        field_dict: dict[str, Any] = {}
        field_dict.update(self.additional_properties)
        field_dict.update({})
        if version is not UNSET:
            field_dict["version"] = version
        if pre_start is not UNSET:
            field_dict["preStart"] = pre_start
        if pre_pause is not UNSET:
            field_dict["prePause"] = pre_pause
        if post_resume is not UNSET:
            field_dict["postResume"] = post_resume
        if pre_terminate is not UNSET:
            field_dict["preTerminate"] = pre_terminate
        if periodic is not UNSET:
            field_dict["periodic"] = periodic

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        from ..models.lifecycle_hook import LifecycleHook
        from ..models.periodic_lifecycle_hook import PeriodicLifecycleHook

        d = dict(src_dict)
        version = d.pop("version", UNSET)

        _pre_start = d.pop("preStart", UNSET)
        pre_start: LifecycleHook | Unset
        if isinstance(_pre_start, Unset):
            pre_start = UNSET
        else:
            pre_start = LifecycleHook.from_dict(_pre_start)

        _pre_pause = d.pop("prePause", UNSET)
        pre_pause: LifecycleHook | Unset
        if isinstance(_pre_pause, Unset):
            pre_pause = UNSET
        else:
            pre_pause = LifecycleHook.from_dict(_pre_pause)

        _post_resume = d.pop("postResume", UNSET)
        post_resume: LifecycleHook | Unset
        if isinstance(_post_resume, Unset):
            post_resume = UNSET
        else:
            post_resume = LifecycleHook.from_dict(_post_resume)

        _pre_terminate = d.pop("preTerminate", UNSET)
        pre_terminate: LifecycleHook | Unset
        if isinstance(_pre_terminate, Unset):
            pre_terminate = UNSET
        else:
            pre_terminate = LifecycleHook.from_dict(_pre_terminate)

        _periodic = d.pop("periodic", UNSET)
        periodic: list[PeriodicLifecycleHook] | Unset = UNSET
        if _periodic is not UNSET:
            periodic = []
            for periodic_item_data in _periodic:
                periodic_item = PeriodicLifecycleHook.from_dict(periodic_item_data)

                periodic.append(periodic_item)

        lifecycle_config = cls(
            version=version,
            pre_start=pre_start,
            pre_pause=pre_pause,
            post_resume=post_resume,
            pre_terminate=pre_terminate,
            periodic=periodic,
        )

        lifecycle_config.additional_properties = d
        return lifecycle_config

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
