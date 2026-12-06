# pyright: reportAttributeAccessIssue=false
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

from opensandbox_server.api.schema import ImageSpec, Sandbox, SandboxStatus
from opensandbox_server.services.fast_sandbox.generated import fastpath_pb2 as pb2
from opensandbox_server.services.fast_sandbox.status_mapping import map_reason, map_state

METADATA_PREFIX = "metadata.sandbox.fast.io/"


def cr_matches_metadata(cr: dict, metadata_filter: dict[str, str]) -> bool:
    labels = cr["metadata"].get("labels") or {}
    for key, value in metadata_filter.items():
        if labels.get(f"{METADATA_PREFIX}{key}") != value:
            return False
    return True


def cr_state_from_cr(cr: dict) -> str:
    metadata = cr["metadata"]
    observed = cr.get("status") or {}
    runtime = observed.get("runtime") or {}
    data_plane = observed.get("dataPlane") or {}
    rt_raw = runtime.get("state", "Unknown")
    dp_raw = data_plane.get("state", "Unknown")
    rt = rt_raw.upper()
    dp = dp_raw.upper()

    if rt == "STOPPED":
        state = "Terminated"
    elif rt == "PAUSED":
        state = "Paused"
    elif rt == "PAUSING":
        state = "Pausing"
    elif rt == "RESUMING":
        state = "Resuming"
    elif rt in ("FAILED", "UNAVAILABLE") or dp in ("FAILED", "UNAVAILABLE"):
        state = "Failed"
    elif any(
        c.get("state", "").upper() == "FAILED"
        for c in observed.get("infraComponents", [])
    ):
        state = "Failed"
    elif dp not in ("PENDING", "PUBLISHING") and any(
        b.get("state", "").upper() == "FAILED"
        for b in observed.get("actionBindings", [])
    ):
        state = "Failed"
    elif rt == "STOPPING" or dp == "DRAINING":
        state = "Stopping"
    else:
        generation = metadata.get("generation", 1)
        condition = next(
            (c for c in observed.get("conditions", []) if c.get("type") == "Ready"),
            {},
        )
        if (
            condition.get("status") == "True"
            and condition.get("observedGeneration", 0) >= generation
            and observed.get("observedGeneration", 0) >= generation
            and rt_raw == "Ready"
            and dp_raw == "Ready"
        ):
            state = "Running"
        else:
            state = "Pending"

    if metadata.get("deletionTimestamp") and state not in ("Terminated", "Failed"):
        return "Stopping"
    return state


def sandbox_from_cr(cr: dict) -> Sandbox:
    metadata, spec = cr["metadata"], cr["spec"]
    observed = cr.get("status") or {}
    runtime = observed.get("runtime") or {}
    data_plane = observed.get("dataPlane") or {}
    generation = metadata.get("generation", 1)
    condition = next((c for c in observed.get("conditions", []) if c.get("type") == "Ready"), {})
    info = pb2.SandboxInfo(
        runtime=pb2.RuntimeInfo(
            state=getattr(pb2, "RUNTIME_STATE_" + runtime.get("state", "Unknown").upper(), 0)
        ),
        data_plane=pb2.DataPlaneInfo(
            state=getattr(pb2, "DATA_PLANE_STATE_" + data_plane.get("state", "Unknown").upper(), 0)
        ),
        infra_components=[
            pb2.InfraComponentInfo(
                state=getattr(pb2, "INFRA_COMPONENT_STATE_" + c.get("state", "").upper(), 0)
            )
            for c in observed.get("infraComponents", [])
        ],
        action_bindings=[
            pb2.ActionBindingInfo(
                state=getattr(pb2, "ACTION_STATE_" + b.get("state", "").upper(), 0)
            )
            for b in observed.get("actionBindings", [])
        ],
        ready=(
            condition.get("status") == "True"
            and condition.get("observedGeneration", 0) >= generation
            and observed.get("observedGeneration", 0) >= generation
            and runtime.get("state") == "Ready"
            and data_plane.get("state") == "Ready"
        ),
    )
    state = map_state(info)
    if metadata.get("deletionTimestamp") and state not in ("Terminated", "Failed"):
        state = "Stopping"
    return Sandbox(
        id=metadata["name"],
        image=ImageSpec(uri=spec["image"], auth=None),
        snapshotId=None,
        platform=None,
        allocation=None,
        entrypoint=list(spec.get("command") or []) + list(spec.get("args") or []),
        metadata={
            key.removeprefix(METADATA_PREFIX): value
            for key, value in (metadata.get("labels") or {}).items()
            if key.startswith(METADATA_PREFIX)
        },
        extensions={"poolRef": spec["poolRef"]},
        createdAt=metadata["creationTimestamp"],
        expiresAt=spec.get("expireTime"),
        status=SandboxStatus(
            state=state,
            reason=condition.get("reason") or map_reason(info),
            message=condition.get("message") or runtime.get("message"),
            lastTransitionAt=condition.get("lastTransitionTime")
            or runtime.get("lastTransitionTime"),
        ),
    )
