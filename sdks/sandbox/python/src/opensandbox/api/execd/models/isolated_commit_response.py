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

T = TypeVar("T", bound="IsolatedCommitResponse")


@_attrs_define
class IsolatedCommitResponse:
    """Summary of a completed isolated session overlay commit

    Attributes:
        committed_paths (list[str]): Persisted overlay mount paths committed in shallow-to-deep mount order Example:
            ['/workspace'].
        files_written (int): Count of regular files, symlinks, and directories materialized into the lower mount(s)
            Example: 3.
        entries_deleted (int): Count of lower entries removed via whiteouts or opaque directory replacement Example: 1.
        upper_reset (bool): Whether the committed upper and work directories were reset after commit
    """

    committed_paths: list[str]
    files_written: int
    entries_deleted: int
    upper_reset: bool
    additional_properties: dict[str, Any] = _attrs_field(init=False, factory=dict)

    def to_dict(self) -> dict[str, Any]:
        committed_paths = self.committed_paths

        files_written = self.files_written

        entries_deleted = self.entries_deleted

        upper_reset = self.upper_reset

        field_dict: dict[str, Any] = {}
        field_dict.update(self.additional_properties)
        field_dict.update(
            {
                "committed_paths": committed_paths,
                "files_written": files_written,
                "entries_deleted": entries_deleted,
                "upper_reset": upper_reset,
            }
        )

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        committed_paths = cast(list[str], d.pop("committed_paths"))

        files_written = d.pop("files_written")

        entries_deleted = d.pop("entries_deleted")

        upper_reset = d.pop("upper_reset")

        isolated_commit_response = cls(
            committed_paths=committed_paths,
            files_written=files_written,
            entries_deleted=entries_deleted,
            upper_reset=upper_reset,
        )

        isolated_commit_response.additional_properties = d
        return isolated_commit_response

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
