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

from ..models.lifecycle_run_result_reason import LifecycleRunResultReason
from ..types import UNSET, Unset

T = TypeVar("T", bound="LifecycleRunResult")


@_attrs_define
class LifecycleRunResult:
    """
    Attributes:
        executed (bool): `false` only when there was no hook to run or the run timed out.
            A hook that ran and failed is `true`.
             Example: True.
        duration_ms (int): Wall time of the run, including one that timed out Example: 412.
        reason (LifecycleRunResultReason | Unset): Why nothing ran; present only when `executed` is `false` Example:
            not_configured.
        exit_code (int | Unset): Exit code of the hook. Omitted when there is none because the command
            could not be started or was killed.
        error (str | Unset): Why the command could not run to an exit code
        stdout (str | Unset): Last 4 KiB the hook wrote to stdout
        stderr (str | Unset): Last 4 KiB the hook wrote to stderr
    """

    executed: bool
    duration_ms: int
    reason: LifecycleRunResultReason | Unset = UNSET
    exit_code: int | Unset = UNSET
    error: str | Unset = UNSET
    stdout: str | Unset = UNSET
    stderr: str | Unset = UNSET
    additional_properties: dict[str, Any] = _attrs_field(init=False, factory=dict)

    def to_dict(self) -> dict[str, Any]:
        executed = self.executed

        duration_ms = self.duration_ms

        reason: str | Unset = UNSET
        if not isinstance(self.reason, Unset):
            reason = self.reason.value

        exit_code = self.exit_code

        error = self.error

        stdout = self.stdout

        stderr = self.stderr

        field_dict: dict[str, Any] = {}
        field_dict.update(self.additional_properties)
        field_dict.update(
            {
                "executed": executed,
                "durationMs": duration_ms,
            }
        )
        if reason is not UNSET:
            field_dict["reason"] = reason
        if exit_code is not UNSET:
            field_dict["exitCode"] = exit_code
        if error is not UNSET:
            field_dict["error"] = error
        if stdout is not UNSET:
            field_dict["stdout"] = stdout
        if stderr is not UNSET:
            field_dict["stderr"] = stderr

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        executed = d.pop("executed")

        duration_ms = d.pop("durationMs")

        _reason = d.pop("reason", UNSET)
        reason: LifecycleRunResultReason | Unset
        if isinstance(_reason, Unset):
            reason = UNSET
        else:
            reason = LifecycleRunResultReason(_reason)

        exit_code = d.pop("exitCode", UNSET)

        error = d.pop("error", UNSET)

        stdout = d.pop("stdout", UNSET)

        stderr = d.pop("stderr", UNSET)

        lifecycle_run_result = cls(
            executed=executed,
            duration_ms=duration_ms,
            reason=reason,
            exit_code=exit_code,
            error=error,
            stdout=stdout,
            stderr=stderr,
        )

        lifecycle_run_result.additional_properties = d
        return lifecycle_run_result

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
