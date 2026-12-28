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

import datetime
from collections.abc import Mapping
from typing import Any, TypeVar

from attrs import define as _attrs_define
from attrs import field as _attrs_field
from dateutil.parser import isoparse

from ..types import UNSET, Unset

T = TypeVar("T", bound="PeriodicLifecycleHookStatus")


@_attrs_define
class PeriodicLifecycleHookStatus:
    """
    Attributes:
        name (str): Name of the periodic hook Example: checkpoint.
        consecutive_failures (int): Number of failed runs since the last successful one
        last_run_at (datetime.datetime | Unset): Start time of the most recent finished run; omitted before the first
            one finishes Example: 2026-12-22T09:08:05Z.
        last_exit_code (int | Unset): Exit code of that run. Omitted when there is none because the command could
            not be started or was killed, for example on timeout.
        next_run_at (datetime.datetime | Unset): Next scheduled run; omitted once the hook has been disabled Example:
            2026-12-22T09:13:05Z.
    """

    name: str
    consecutive_failures: int
    last_run_at: datetime.datetime | Unset = UNSET
    last_exit_code: int | Unset = UNSET
    next_run_at: datetime.datetime | Unset = UNSET
    additional_properties: dict[str, Any] = _attrs_field(init=False, factory=dict)

    def to_dict(self) -> dict[str, Any]:
        name = self.name

        consecutive_failures = self.consecutive_failures

        last_run_at: str | Unset = UNSET
        if not isinstance(self.last_run_at, Unset):
            last_run_at = self.last_run_at.isoformat()

        last_exit_code = self.last_exit_code

        next_run_at: str | Unset = UNSET
        if not isinstance(self.next_run_at, Unset):
            next_run_at = self.next_run_at.isoformat()

        field_dict: dict[str, Any] = {}
        field_dict.update(self.additional_properties)
        field_dict.update(
            {
                "name": name,
                "consecutiveFailures": consecutive_failures,
            }
        )
        if last_run_at is not UNSET:
            field_dict["lastRunAt"] = last_run_at
        if last_exit_code is not UNSET:
            field_dict["lastExitCode"] = last_exit_code
        if next_run_at is not UNSET:
            field_dict["nextRunAt"] = next_run_at

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        name = d.pop("name")

        consecutive_failures = d.pop("consecutiveFailures")

        _last_run_at = d.pop("lastRunAt", UNSET)
        last_run_at: datetime.datetime | Unset
        if isinstance(_last_run_at, Unset):
            last_run_at = UNSET
        else:
            last_run_at = isoparse(_last_run_at)

        last_exit_code = d.pop("lastExitCode", UNSET)

        _next_run_at = d.pop("nextRunAt", UNSET)
        next_run_at: datetime.datetime | Unset
        if isinstance(_next_run_at, Unset):
            next_run_at = UNSET
        else:
            next_run_at = isoparse(_next_run_at)

        periodic_lifecycle_hook_status = cls(
            name=name,
            consecutive_failures=consecutive_failures,
            last_run_at=last_run_at,
            last_exit_code=last_exit_code,
            next_run_at=next_run_at,
        )

        periodic_lifecycle_hook_status.additional_properties = d
        return periodic_lifecycle_hook_status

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
