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

import copy
from typing import Any


_REDACTED = "[REDACTED]"


def _redact_image_auth(image: Any) -> Any:
    if not isinstance(image, dict):
        return image
    out = copy.deepcopy(image)
    auth = out.get("auth")
    if isinstance(auth, dict) and auth:
        sanitized = dict(auth)
        if "password" in sanitized:
            sanitized["password"] = _REDACTED
        if "token" in sanitized:
            sanitized["token"] = _REDACTED
        out["auth"] = sanitized
    return out


def _redact_volumes(volumes: Any) -> Any:
    if not isinstance(volumes, list):
        return volumes
    out: list[Any] = []
    for vol in volumes:
        if not isinstance(vol, dict):
            out.append(vol)
            continue
        item = copy.deepcopy(vol)
        for key in ("ossfs", "s3", "credentials"):
            block = item.get(key)
            if isinstance(block, dict):
                cleaned = dict(block)
                for secret_key in (
                    "accessKeyId",
                    "accessKeySecret",
                    "secretAccessKey",
                    "sessionToken",
                    "password",
                    "token",
                ):
                    if secret_key in cleaned:
                        cleaned[secret_key] = _REDACTED
                item[key] = cleaned
        out.append(item)
    return out


def _redact_env(env: Any) -> Any:
    if not isinstance(env, dict):
        return env
    out: dict[str, Any] = {}
    for key, value in env.items():
        name = str(key)
        lowered = name.lower()
        if any(
            marker in lowered
            for marker in ("secret", "password", "token", "credential", "api_key", "apikey")
        ):
            out[name] = _REDACTED
        else:
            out[name] = value
    return out


def sanitize_create_request_for_history(body: dict[str, Any] | None) -> dict[str, Any] | None:
    """Persist only non-secret create fields; never store raw credentials."""
    if not body or not isinstance(body, dict):
        return None
    snapshot: dict[str, Any] = {}
    if body.get("metadata") is not None:
        snapshot["metadata"] = body.get("metadata")
    if body.get("resourceLimits") is not None:
        snapshot["resourceLimits"] = body.get("resourceLimits")
    if body.get("resourceRequests") is not None:
        snapshot["resourceRequests"] = body.get("resourceRequests")
    if body.get("timeout") is not None:
        snapshot["timeout"] = body.get("timeout")
    if body.get("templateId") is not None:
        snapshot["template_id"] = body.get("templateId")
    if body.get("snapshotId") is not None:
        snapshot["snapshot_id"] = body.get("snapshotId")
    extensions = body.get("extensions")
    if isinstance(extensions, dict):
        pool_ref = extensions.get("poolRef")
        if pool_ref:
            snapshot["pool_ref"] = str(pool_ref)
    if body.get("image") is not None:
        snapshot["requested_image"] = _redact_image_auth(body.get("image"))
    if body.get("env") is not None:
        snapshot["env"] = _redact_env(body.get("env"))
    if body.get("volumes") is not None:
        snapshot["volumes"] = _redact_volumes(body.get("volumes"))
    snapshot["provisioning_kind"] = _provisioning_kind(body)
    return snapshot or None


def _provisioning_kind(body: dict[str, Any]) -> str:
    snapshot_id = str(body.get("snapshotId") or "").strip()
    template_id = str(body.get("templateId") or "").strip()
    extensions = body.get("extensions") if isinstance(body.get("extensions"), dict) else {}
    pool_ref = str(extensions.get("poolRef") or "").strip()
    if snapshot_id:
        return "snapshot"
    if template_id:
        return "template"
    if pool_ref and body.get("image") is None:
        return "pool"
    return "image"


def merge_create_request_for_upsert(
    existing: dict[str, Any] | None,
    incoming: dict[str, Any] | None,
) -> dict[str, Any] | None:
    """Keep server lifecycle provenance when the BFF would only add a console snapshot."""
    if incoming is None:
        return existing
    if not existing:
        return incoming
    if existing.get("provisioning_kind") and not incoming.get("resolved_image_uri"):
        merged = dict(existing)
        for key in ("metadata", "resourceLimits", "resourceRequests", "timeout"):
            if key in incoming and incoming[key] is not None:
                merged[key] = incoming[key]
        return merged
    return incoming