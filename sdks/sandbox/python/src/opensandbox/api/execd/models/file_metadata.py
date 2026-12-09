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
from typing import Any, TypeVar

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

T = TypeVar("T", bound="FileMetadata")


@_attrs_define
class FileMetadata:
    """File metadata for upload operations

    Attributes:
        path (str | Unset): Target file path Example: /workspace/upload.txt.
        owner (str | Unset): File owner name or decimal UID string on ordinary Unix filesystem routes Example: admin.
        group (str | Unset): File group name or decimal GID string on ordinary Unix filesystem routes Example: admin.
        mode (int | Unset): File permissions in octal Example: 755.
        replace_symlink (bool | Unset): When the last component of `path` is a symbolic link, replace the link itself
            with the uploaded file instead of writing to where it leads (a dangling link too). The file is staged and
            renamed over `path` with `owner`, `group` and `mode` already applied, and is never written in place, so a link
            put at `path` meanwhile is replaced, not followed; the directory must be writable. Nothing is taken from the
            link's target: without `mode` the file gets the mode of a new file. Links in parent directories are followed as
            before. Isolated-session uploads honor it in every session view, the workspace views included; there the file
            goes to the session's user as every isolated write does, and a workspace view still refuses a link in a parent
            directory. Default: False. Example: True.
    """

    path: str | Unset = UNSET
    owner: str | Unset = UNSET
    group: str | Unset = UNSET
    mode: int | Unset = UNSET
    replace_symlink: bool | Unset = False
    additional_properties: dict[str, Any] = _attrs_field(init=False, factory=dict)

    def to_dict(self) -> dict[str, Any]:
        path = self.path

        owner = self.owner

        group = self.group

        mode = self.mode

        replace_symlink = self.replace_symlink

        field_dict: dict[str, Any] = {}
        field_dict.update(self.additional_properties)
        field_dict.update({})
        if path is not UNSET:
            field_dict["path"] = path
        if owner is not UNSET:
            field_dict["owner"] = owner
        if group is not UNSET:
            field_dict["group"] = group
        if mode is not UNSET:
            field_dict["mode"] = mode
        if replace_symlink is not UNSET:
            field_dict["replace_symlink"] = replace_symlink

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        path = d.pop("path", UNSET)

        owner = d.pop("owner", UNSET)

        group = d.pop("group", UNSET)

        mode = d.pop("mode", UNSET)

        replace_symlink = d.pop("replace_symlink", UNSET)

        file_metadata = cls(
            path=path,
            owner=owner,
            group=group,
            mode=mode,
            replace_symlink=replace_symlink,
        )

        file_metadata.additional_properties = d
        return file_metadata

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
