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

T = TypeVar("T", bound="PtySessionStatusResponse")


@_attrs_define
class PtySessionStatusResponse:
    """Status and replay byte offset of an existing PTY session

    Attributes:
        session_id (str): Unique PTY session ID Example: f47ac10b-58cc-4372-a567-0e02b2c3d479.
        running (bool): Whether the underlying shell process is currently alive Example: True.
        output_offset (int): Next byte offset in the replay stream; pass as `since` when reconnecting to
            `/pty/{sessionId}/ws` Example: 1024.
    """

    session_id: str
    running: bool
    output_offset: int
    additional_properties: dict[str, Any] = _attrs_field(init=False, factory=dict)

    def to_dict(self) -> dict[str, Any]:
        session_id = self.session_id

        running = self.running

        output_offset = self.output_offset

        field_dict: dict[str, Any] = {}
        field_dict.update(self.additional_properties)
        field_dict.update(
            {
                "session_id": session_id,
                "running": running,
                "output_offset": output_offset,
            }
        )

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        session_id = d.pop("session_id")

        running = d.pop("running")

        output_offset = d.pop("output_offset")

        pty_session_status_response = cls(
            session_id=session_id,
            running=running,
            output_offset=output_offset,
        )

        pty_session_status_response.additional_properties = d
        return pty_session_status_response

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
