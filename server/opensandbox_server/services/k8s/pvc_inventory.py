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

"""Inventory of server-managed PVCs, persisted on the sandbox workload CR."""

from __future__ import annotations

import json
from dataclasses import dataclass
from typing import Any, Iterable, Optional

from opensandbox_server.services.constants import SANDBOX_MANAGED_PVCS_ANNOTATION


@dataclass(frozen=True)
class ManagedPvc:
    name: str
    uid: Optional[str]


def encode_managed_pvcs(pvcs: Iterable[ManagedPvc]) -> Optional[str]:
    """Encode the inventory, or return None if a claim has no UID.

    A claim without a UID cannot be verified on delete, so the inventory is not
    recorded and cleanup keeps label discovery.
    """
    entries = []
    for pvc in pvcs:
        if not pvc.uid:
            return None
        entries.append({"name": pvc.name, "uid": pvc.uid})
    return json.dumps(entries, separators=(",", ":"))


def managed_pvcs_from_workload(workload: Any) -> Optional[list[ManagedPvc]]:
    """Return the recorded inventory, or None when it is unknown.

    An absent or malformed annotation is unknown, not empty. Callers fall back to
    label discovery on None.
    """
    if not isinstance(workload, dict):
        return None
    metadata = workload.get("metadata")
    annotations = metadata.get("annotations") if isinstance(metadata, dict) else None
    raw = annotations.get(SANDBOX_MANAGED_PVCS_ANNOTATION) if isinstance(annotations, dict) else None
    if not isinstance(raw, str):
        return None
    try:
        entries = json.loads(raw)
    except (ValueError, RecursionError):
        return None
    if not isinstance(entries, list):
        return None
    pvcs: list[ManagedPvc] = []
    for entry in entries:
        if not isinstance(entry, dict):
            return None
        name = entry.get("name")
        uid = entry.get("uid")
        if not (isinstance(name, str) and name and isinstance(uid, str) and uid):
            return None
        pvcs.append(ManagedPvc(name=name, uid=uid))
    return pvcs
