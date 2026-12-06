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

T = TypeVar("T", bound="IsolatedCommitRequest")


@_attrs_define
class IsolatedCommitRequest:
    """Options for committing persisted overlay upper directories into their lower mounts

    Attributes:
        paths (list[str] | Unset): Persisted overlay mount paths to commit. When omitted or empty, commits all persisted
            overlays of the session in shallow-to-deep mount order (matching bubblewrap mount order, e.g. `/` before
            `/workspace`). Unknown, duplicate, or non-persisted-overlay paths are rejected with `400` before mutating any
            mount. Example: ['/workspace'].
        reset_upper_after (bool | Unset): When true (default false), clears the committed upper and work directories
            after a successful commit and restarts an active session's isolated shell over a fresh overlay mount on top of
            the newly committed lower directory. Default: False.
    """

    paths: list[str] | Unset = UNSET
    reset_upper_after: bool | Unset = False
    additional_properties: dict[str, Any] = _attrs_field(init=False, factory=dict)

    def to_dict(self) -> dict[str, Any]:
        paths: list[str] | Unset = UNSET
        if not isinstance(self.paths, Unset):
            paths = self.paths

        reset_upper_after = self.reset_upper_after

        field_dict: dict[str, Any] = {}
        field_dict.update(self.additional_properties)
        field_dict.update({})
        if paths is not UNSET:
            field_dict["paths"] = paths
        if reset_upper_after is not UNSET:
            field_dict["reset_upper_after"] = reset_upper_after

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        paths = cast(list[str], d.pop("paths", UNSET))

        reset_upper_after = d.pop("reset_upper_after", UNSET)

        isolated_commit_request = cls(
            paths=paths,
            reset_upper_after=reset_upper_after,
        )

        isolated_commit_request.additional_properties = d
        return isolated_commit_request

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
