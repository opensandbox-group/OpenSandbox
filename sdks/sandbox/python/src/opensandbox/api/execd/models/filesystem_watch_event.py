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

from ..models.filesystem_watch_event_type import FilesystemWatchEventType
from ..types import UNSET, Unset

T = TypeVar("T", bound="FilesystemWatchEvent")


@_attrs_define
class FilesystemWatchEvent:
    """One event of a filesystem watch stream

    Attributes:
        type_ (FilesystemWatchEventType): `rename` with `new_path` is a move within the watched tree; without
            it, a move out of the tree. A move into the tree is a `create`.
            `ping` events have the fields of `ServerStreamEvent`.
             Example: create.
        timestamp (int): When execd read the event (Unix milliseconds) Example: 1700000000000.
        path (str | Unset): Absolute path of the entry, or of the watched directory on `init` Example:
            /workspace/project/out.txt.
        new_path (str | Unset): Destination of a `rename` within the watched tree Example:
            /workspace/project/renamed.txt.
        is_dir (bool | Unset): Whether the entry is a directory, on change events
        recursive (bool | Unset): Whether subdirectories are watched, on `init` Example: True.
        error (str | Unset): Why the stream ended, on `error` Example: watch: watched directory is no longer available.
    """

    type_: FilesystemWatchEventType
    timestamp: int
    path: str | Unset = UNSET
    new_path: str | Unset = UNSET
    is_dir: bool | Unset = UNSET
    recursive: bool | Unset = UNSET
    error: str | Unset = UNSET
    additional_properties: dict[str, Any] = _attrs_field(init=False, factory=dict)

    def to_dict(self) -> dict[str, Any]:
        type_ = self.type_.value

        timestamp = self.timestamp

        path = self.path

        new_path = self.new_path

        is_dir = self.is_dir

        recursive = self.recursive

        error = self.error

        field_dict: dict[str, Any] = {}
        field_dict.update(self.additional_properties)
        field_dict.update(
            {
                "type": type_,
                "timestamp": timestamp,
            }
        )
        if path is not UNSET:
            field_dict["path"] = path
        if new_path is not UNSET:
            field_dict["new_path"] = new_path
        if is_dir is not UNSET:
            field_dict["is_dir"] = is_dir
        if recursive is not UNSET:
            field_dict["recursive"] = recursive
        if error is not UNSET:
            field_dict["error"] = error

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        type_ = FilesystemWatchEventType(d.pop("type"))

        timestamp = d.pop("timestamp")

        path = d.pop("path", UNSET)

        new_path = d.pop("new_path", UNSET)

        is_dir = d.pop("is_dir", UNSET)

        recursive = d.pop("recursive", UNSET)

        error = d.pop("error", UNSET)

        filesystem_watch_event = cls(
            type_=type_,
            timestamp=timestamp,
            path=path,
            new_path=new_path,
            is_dir=is_dir,
            recursive=recursive,
            error=error,
        )

        filesystem_watch_event.additional_properties = d
        return filesystem_watch_event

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
