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
    from ..models.code_context import CodeContext


T = TypeVar("T", bound="RunCodeRequest")


@_attrs_define
class RunCodeRequest:
    """Request to execute code in a context

    Attributes:
        code (str): Source code to execute Example: import numpy as np
            result = np.array([1, 2, 3])
            print(result)
            .
        context (CodeContext | Unset): Code execution context with session identifier
        cancel_on_disconnect (bool | Unset): When true, cancel the foreground execution when the HTTP/SSE client
            disconnects. Default false keeps foreground execution decoupled from client disconnects. Ignored for background-
            command execution. Only foreground `/command` and `/code` executions honor the flag: `/session/{sessionId}/run`
            and isolated `/v1/isolated/session/{sessionId}/run` ignore it, older execd versions ignore the unknown field,
            and the disconnect must reach execd (an intermediate proxy may keep the stream open). Default: False.
    """

    code: str
    context: CodeContext | Unset = UNSET
    cancel_on_disconnect: bool | Unset = False
    additional_properties: dict[str, Any] = _attrs_field(init=False, factory=dict)

    def to_dict(self) -> dict[str, Any]:
        code = self.code

        context: dict[str, Any] | Unset = UNSET
        if not isinstance(self.context, Unset):
            context = self.context.to_dict()

        cancel_on_disconnect = self.cancel_on_disconnect

        field_dict: dict[str, Any] = {}
        field_dict.update(self.additional_properties)
        field_dict.update(
            {
                "code": code,
            }
        )
        if context is not UNSET:
            field_dict["context"] = context
        if cancel_on_disconnect is not UNSET:
            field_dict["cancel_on_disconnect"] = cancel_on_disconnect

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        from ..models.code_context import CodeContext

        d = dict(src_dict)
        code = d.pop("code")

        _context = d.pop("context", UNSET)
        context: CodeContext | Unset
        if isinstance(_context, Unset):
            context = UNSET
        else:
            context = CodeContext.from_dict(_context)

        cancel_on_disconnect = d.pop("cancel_on_disconnect", UNSET)

        run_code_request = cls(
            code=code,
            context=context,
            cancel_on_disconnect=cancel_on_disconnect,
        )

        run_code_request.additional_properties = d
        return run_code_request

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
