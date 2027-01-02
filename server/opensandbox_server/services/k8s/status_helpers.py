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

from __future__ import annotations

from typing import Any, Dict

POOL_CAPACITY_EXHAUSTED_REASON = "POOL_CAPACITY_EXHAUSTED"
IMAGE_PULL_FAILING_REASON = "IMAGE_PULL_FAILING"
# The reasons the controller puts on the Progressing condition of a Pending sandbox.
IMAGE_PULL_CONDITION_REASONS = frozenset({"ErrImagePull", "ImagePullBackOff"})


def _normalize_create_status(status_info: Dict[str, Any]) -> Dict[str, Any]:
    if status_info.get("state") != "Allocated":
        return status_info
    return {
        **status_info,
        "state": "Running",
        "message": "Pod has IP assigned and sandbox is ready for requests",
    }


def _is_unschedulable_status(status_info: Dict[str, Any]) -> bool:
    reason = str(status_info.get("reason") or "")
    return reason == "POD_PLATFORM_UNSCHEDULABLE"


def _is_pool_capacity_exhausted_status(status_info: Dict[str, Any]) -> bool:
    reason = str(status_info.get("reason") or "")
    return reason == POOL_CAPACITY_EXHAUSTED_REASON


QUOTA_EXCEEDED_MESSAGE_MARKER = "exceeded quota"


def _is_quota_exhausted_status(status_info: Dict[str, Any]) -> bool:
    """True when the workload condition reports a quota admission rejection.

    Agent Sandbox reports ReconcilerError, OpenKruise Agents reports
    PodCreateFailed. Other errors with these reasons may be transient.
    """
    reason = str(status_info.get("reason") or "")
    message = str(status_info.get("message") or "")
    return (
        reason in ("ReconcilerError", "PodCreateFailed")
        and QUOTA_EXCEEDED_MESSAGE_MARKER in message.lower()
    )
