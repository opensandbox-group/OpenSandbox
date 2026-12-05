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

"""Translate between the OpenSandbox create contract and the Sandswap human API.

Sandswap accepts a strict subset of the public create request. Fields it has
no meaning for are rejected with a clear error instead of being silently
ignored, mirroring the fast-sandbox backend.
"""

from __future__ import annotations

import math
import re
from dataclasses import dataclass, field
from typing import Dict, List, Optional, Tuple

from opensandbox_server.api.schema import CreateSandboxRequest
from opensandbox_server.services.helpers import parse_memory_limit

#: OpenSandbox sandbox ids embed the Sandswap SandFS id so the data plane can
#: route on the path alone (the same "ID prefix is the dispatcher" rule as fsb-).
SANDBOX_ID_PREFIX = "ssw-"
SANDBOX_ID_PATTERN = re.compile(r"^ssw-sandfs-[a-z0-9]{1,32}$")

# Sandswap runs no persistent workload: nothing executes between commands, so
# only entrypoints that would idle forever in a container are accepted.
IDLE_ENTRYPOINTS = (
    ("tail", "-f", "/dev/null"),
    ("sleep", "infinity"),
    ("sleep", "inf"),
)


class UnsupportedFieldError(ValueError):
    """A CreateSandboxRequest field cannot be honored by the sandswap backend."""

    def __init__(self, field: str, reason: str) -> None:
        super().__init__(f"{field}: {reason}")
        self.field = field
        self.reason = reason


@dataclass
class SandswapCreateSpec:
    """The Sandswap view of a create request plus the OpenSandbox-only fields."""

    template: str
    mode: str
    vcpus: int = 0
    memory_mb: int = 0
    image_uri: str = ""
    env: Dict[str, str] = field(default_factory=dict)
    metadata: Dict[str, str] = field(default_factory=dict)
    entrypoint: List[str] = field(default_factory=list)

    def to_sandfs_request(self, agent_id: str, name: str, description: str) -> dict:
        body: dict = {
            "agent_id": agent_id,
            "name": name,
            "description": description,
            "template": self.template,
            "mode": self.mode,
        }
        if self.vcpus:
            body["vcpus"] = self.vcpus
        if self.memory_mb:
            body["memory_mb"] = self.memory_mb
        return body


def sandbox_id_from_sandfs_id(sandfs_id: str) -> str:
    return f"{SANDBOX_ID_PREFIX}{sandfs_id}"


def sandfs_id_from_sandbox_id(sandbox_id: str) -> str:
    """Return the SandFS id, or raise ValueError for a foreign/malformed id.

    The id is interpolated into a human API path, and the gateway refuses
    encoded paths outright; the strict shape check keeps that from being a
    traversal surface.
    """
    if not SANDBOX_ID_PATTERN.fullmatch(sandbox_id):
        raise ValueError(f"{sandbox_id!r} is not a sandswap sandbox id")
    return sandbox_id[len(SANDBOX_ID_PREFIX) :]


def map_status(remote_status: str) -> Tuple[str, Optional[str], Optional[str]]:
    """Map a SandFS lifecycle status to (state, reason, message).

    ``detaching``/``detached`` are Sandswap template-swap states driven by the
    operator, not pause: the sandbox stays Running from OpenSandbox's view and
    only reports why exec is refused until the template is re-attached.
    """
    status = (remote_status or "").strip()
    if not status:
        return "Running", None, None
    if status == "deleting":
        return "Stopping", "DELETING", "The SandFS is being deleted."
    if status in ("detaching", "detached"):
        return (
            "Running",
            "TEMPLATE_DETACHED",
            "The SandFS template is detached by Sandswap; commands are refused until it is re-attached.",
        )
    return "Running", status.upper(), f"SandFS status: {status}"


def map_create_request(request: CreateSandboxRequest, config) -> SandswapCreateSpec:
    """Map the accepted request subset; raise UnsupportedFieldError for anything else."""
    _reject_unsupported_fields(request)

    image = request.image
    if image is None or not image.uri.strip():
        raise UnsupportedFieldError("image", "a non-empty image.uri is required on sandswap")
    if image.auth is not None:
        raise UnsupportedFieldError(
            "image.auth",
            "private-registry credentials are not carried to sandswap; templates are "
            "pre-registered on the Sandswap storage plane",
        )
    template = config.template_map.get(image.uri) or config.default_template
    if not template:
        raise UnsupportedFieldError(
            "image",
            f"no Sandswap template is mapped for image {image.uri!r}; register one and add it "
            "to [sandswap].template_map or set [sandswap].default_template",
        )

    vcpus, memory_mb = _map_resource_limits(request)

    env: Dict[str, str] = {}
    for key, value in (request.env or {}).items():
        if value is None:
            raise UnsupportedFieldError(
                "env", f"null value for environment variable {key!r} is not supported"
            )
        env[key] = value

    return SandswapCreateSpec(
        template=template,
        mode=config.mode,
        vcpus=vcpus,
        memory_mb=memory_mb,
        image_uri=image.uri.strip(),
        env=env,
        metadata=dict(request.metadata or {}),
        entrypoint=list(request.entrypoint or []),
    )


def _reject_unsupported_fields(request: CreateSandboxRequest) -> None:
    if request.snapshot_id:
        raise UnsupportedFieldError(
            "snapshotId", "snapshots are not supported by the sandswap backend"
        )
    if request.template_id:
        raise UnsupportedFieldError(
            "templateId", "fsb templates are not supported by the sandswap backend"
        )
    if request.lifecycle is not None:
        raise UnsupportedFieldError(
            "lifecycle",
            "lifecycle hooks, idlePolicy and renewalPolicy are not supported by the "
            "sandswap backend",
        )
    if request.platform is not None:
        raise UnsupportedFieldError(
            "platform", "placement is decided by the Sandswap gateway, not per sandbox"
        )
    if request.resource_requests is not None:
        raise UnsupportedFieldError(
            "resourceRequests", "only resourceLimits.cpu and resourceLimits.memory are honored"
        )
    if request.network_policy is not None:
        raise UnsupportedFieldError(
            "networkPolicy",
            "outbound network policy is not supported by the sandswap backend; Sandswap "
            "expects a third-party egress enforcer",
        )
    if request.credential_proxy is not None:
        raise UnsupportedFieldError(
            "credentialProxy", "the credential proxy is not supported by the sandswap backend"
        )
    if request.secure_access:
        raise UnsupportedFieldError(
            "secureAccess", "secure endpoint access is not supported by the sandswap backend"
        )
    if request.volumes:
        raise UnsupportedFieldError(
            "volumes", "the SandFS is the only writable storage of a sandswap sandbox"
        )
    if request.extensions:
        raise UnsupportedFieldError(
            "extensions", "extension keys are rejected unless explicitly supported by sandswap"
        )
    entrypoint = tuple(request.entrypoint or ())
    if entrypoint not in IDLE_ENTRYPOINTS:
        raise UnsupportedFieldError(
            "entrypoint",
            "sandswap runs no persistent workload; only an idling entrypoint "
            f"{[list(item) for item in IDLE_ENTRYPOINTS]} is accepted",
        )


def _map_resource_limits(request: CreateSandboxRequest) -> Tuple[int, int]:
    limits = (request.resource_limits.root if request.resource_limits is not None else {}) or {}
    unknown = sorted(set(limits) - {"cpu", "memory"})
    if unknown:
        raise UnsupportedFieldError(
            "resourceLimits",
            f"only cpu and memory are honored by sandswap; got {', '.join(unknown)}",
        )
    vcpus = _parse_vcpus(limits.get("cpu"))
    memory_mb = _parse_memory_mb(limits.get("memory"))
    return vcpus, memory_mb


def _parse_vcpus(value: Optional[str]) -> int:
    if value is None or not value.strip():
        return 0
    text = value.strip().lower()
    try:
        cores = float(text[:-1]) / 1000 if text.endswith("m") else float(text)
    except ValueError as exc:
        raise UnsupportedFieldError("resourceLimits.cpu", f"{value!r} is not a CPU quantity") from exc
    if not math.isfinite(cores) or cores <= 0:
        raise UnsupportedFieldError("resourceLimits.cpu", f"{value!r} must be positive")
    # Sandswap schedules whole vCPUs; a fractional request still gets one.
    return max(1, math.ceil(cores - 1e-9))


def _parse_memory_mb(value: Optional[str]) -> int:
    if value is None or not value.strip():
        return 0
    limit_bytes = parse_memory_limit(value.strip())
    if limit_bytes is None or limit_bytes <= 0:
        raise UnsupportedFieldError(
            "resourceLimits.memory", f"{value!r} is not a memory quantity"
        )
    return max(1, math.ceil(limit_bytes / (1024 * 1024)))
