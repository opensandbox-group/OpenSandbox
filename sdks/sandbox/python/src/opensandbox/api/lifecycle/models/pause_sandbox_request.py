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
from typing import Any, TypeVar, cast

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

T = TypeVar("T", bound="PauseSandboxRequest")


@_attrs_define
class PauseSandboxRequest:
    """
    Attributes:
        optimize (bool | None | Unset): Request best-effort pre-pause optimization for this single pause call
            (reclaiming clean guest page cache and slabs before checkpointing).
            Omit or pass null/false for standard pause behavior. Enabling may add up to ~1-3s to pause and causes cold reads
            after resume in exchange for smaller checkpoints and faster resume on cache-heavy workloads.
            Unsupported runtimes or templates ignore this hint.
    """

    optimize: bool | None | Unset = UNSET
    additional_properties: dict[str, Any] = _attrs_field(init=False, factory=dict)

    def to_dict(self) -> dict[str, Any]:
        optimize: bool | None | Unset
        if isinstance(self.optimize, Unset):
            optimize = UNSET
        else:
            optimize = self.optimize

        field_dict: dict[str, Any] = {}
        field_dict.update(self.additional_properties)
        field_dict.update({})
        if optimize is not UNSET:
            field_dict["optimize"] = optimize

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)

        def _parse_optimize(data: object) -> bool | None | Unset:
            if data is None:
                return data
            if isinstance(data, Unset):
                return data
            return cast(bool | None | Unset, data)

        optimize = _parse_optimize(d.pop("optimize", UNSET))

        pause_sandbox_request = cls(
            optimize=optimize,
        )

        pause_sandbox_request.additional_properties = d
        return pause_sandbox_request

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
