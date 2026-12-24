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

from ..models.transition_lifecycle_hook_failure_policy import TransitionLifecycleHookFailurePolicy
from ..types import UNSET, Unset

T = TypeVar("T", bound="TransitionLifecycleHook")


@_attrs_define
class TransitionLifecycleHook:
    """A lifecycle hook the server triggers when a sandbox pauses or resumes and
    waits for before completing the transition. Like `LifecycleHook`, the
    command is executed directly as an argv array without implicit shell
    expansion.

    `prePause` finishes before the container freezes and `postResume` runs after
    it thaws, so a pause or resume request for a sandbox with a transition hook
    blocks until the hook completes or times out.

        Attributes:
            command (list[str]): Command and arguments to execute.
            timeout_seconds (int | Unset): Maximum execution time in seconds, up to 300. The server defaults to 60 when
                omitted.
            failure_policy (TransitionLifecycleHookFailurePolicy | Unset): What the transition does when the hook fails,
                times out, or cannot be
                run. `Abort` (the default) cancels the transition and leaves the sandbox
                in its previous state; the pause or resume request then fails with 409
                and error code `SANDBOX::LIFECYCLE_PRE_PAUSE_ABORTED` or
                `SANDBOX::LIFECYCLE_POST_RESUME_ABORTED`. `Continue` completes the
                transition anyway.
                 Default: TransitionLifecycleHookFailurePolicy.ABORT.
    """

    command: list[str]
    timeout_seconds: int | Unset = UNSET
    failure_policy: TransitionLifecycleHookFailurePolicy | Unset = TransitionLifecycleHookFailurePolicy.ABORT

    def to_dict(self) -> dict[str, Any]:
        command = self.command

        timeout_seconds = self.timeout_seconds

        failure_policy: str | Unset = UNSET
        if not isinstance(self.failure_policy, Unset):
            failure_policy = self.failure_policy.value

        field_dict: dict[str, Any] = {}

        field_dict.update(
            {
                "command": command,
            }
        )
        if timeout_seconds is not UNSET:
            field_dict["timeoutSeconds"] = timeout_seconds
        if failure_policy is not UNSET:
            field_dict["failurePolicy"] = failure_policy

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        command = cast(list[str], d.pop("command"))

        timeout_seconds = d.pop("timeoutSeconds", UNSET)

        _failure_policy = d.pop("failurePolicy", UNSET)
        failure_policy: TransitionLifecycleHookFailurePolicy | Unset
        if isinstance(_failure_policy, Unset):
            failure_policy = UNSET
        else:
            failure_policy = TransitionLifecycleHookFailurePolicy(_failure_policy)

        transition_lifecycle_hook = cls(
            command=command,
            timeout_seconds=timeout_seconds,
            failure_policy=failure_policy,
        )

        return transition_lifecycle_hook
