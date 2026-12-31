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

import logging
import re
from typing import TYPE_CHECKING, Dict, Optional

from fastapi import HTTPException, status

from opensandbox_server.constants import (
    RENEW_EXTEND_MAX_SECONDS,
    RENEW_EXTEND_MIN_SECONDS,
)
from opensandbox_server.extensions.codec import access_renew_extend_seconds_from_lifecycle
from opensandbox_server.extensions.keys import (
    ACCESS_RENEW_EXTEND_SECONDS_KEY,
    ANNOTATION_METADATA_PREFIX,
    BOOTSTRAP_EXECD_RUNTIME_INIT_KEY,
    EXTENSIONS_ANNOTATION_PREFIX,
)
from opensandbox_server.services.constants import SandboxErrorCodes

if TYPE_CHECKING:
    from opensandbox_server.api.schema import SandboxLifecycle

logger = logging.getLogger(__name__)

# Shared bounds (constants.py) re-exported under the historical names.
ACCESS_RENEW_EXTEND_SECONDS_MIN = RENEW_EXTEND_MIN_SECONDS
ACCESS_RENEW_EXTEND_SECONDS_MAX = RENEW_EXTEND_MAX_SECONDS

_ANNOTATION_NAME_RE = re.compile(r"^[A-Za-z0-9](?:[-A-Za-z0-9_.]*[A-Za-z0-9])?$")
_ASCII_DIGITS_RE = re.compile(r"^[0-9]+$")
_ANNOTATION_NAME_PREFIX = ANNOTATION_METADATA_PREFIX.partition("/")[2]

_access_renew_deprecation_logged = False


def _warn_access_renew_deprecation() -> None:
    """Log the legacy renew-key deprecation once per process."""
    global _access_renew_deprecation_logged
    if _access_renew_deprecation_logged:
        return
    _access_renew_deprecation_logged = True
    logger.warning(
        f'extensions["{ACCESS_RENEW_EXTEND_SECONDS_KEY}"] is deprecated: use '
        "lifecycle.renewalPolicy.extendSeconds instead. The extensions key stays "
        "supported throughout 1.x and is removed in 2.0."
    )


# TODO(2.0): remove with the legacy request entry (#2289).
def _validate_access_renew_extend_seconds(extensions: Dict[str, str]) -> None:
    """
    Require the deprecated ``access.renew.extend.seconds`` to be an integer
    in [MIN, MAX] seconds; use logs a deprecation warning.

    Args:
        extensions: Non-empty extension map (may omit this key).

    Raises:
        HTTPException: 400 when the key is present but invalid.
    """
    key = ACCESS_RENEW_EXTEND_SECONDS_KEY
    if key not in extensions:
        return
    _warn_access_renew_deprecation()
    raw = extensions[key]
    if raw is None:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_PARAMETER,
                "message": (
                    f'Invalid extensions["{key}"]: expected a string of digits between '
                    f"{ACCESS_RENEW_EXTEND_SECONDS_MIN} and {ACCESS_RENEW_EXTEND_SECONDS_MAX} "
                    "(5 minutes to 24 hours inclusive). Prefer lifecycle.renewalPolicy."
                ),
            },
        )
    s = str(raw).strip()
    if not s:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_PARAMETER,
                "message": (
                    f'Invalid extensions["{key}"]: empty value; omit the key to disable renew-on-access, '
                    f"or use an integer between {ACCESS_RENEW_EXTEND_SECONDS_MIN} and "
                    f"{ACCESS_RENEW_EXTEND_SECONDS_MAX} seconds. Prefer lifecycle.renewalPolicy."
                ),
            },
        )
    if not _ASCII_DIGITS_RE.fullmatch(s):
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_PARAMETER,
                "message": (
                    f'Invalid extensions["{key}"]: must be a base-10 integer string '
                    f"between {ACCESS_RENEW_EXTEND_SECONDS_MIN} and {ACCESS_RENEW_EXTEND_SECONDS_MAX}, got {raw!r}. "
                    "Prefer lifecycle.renewalPolicy."
                ),
            },
        )
    try:
        n = int(s)
    except ValueError as exc:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_PARAMETER,
                "message": (
                    f'Invalid extensions["{key}"]: must be between {ACCESS_RENEW_EXTEND_SECONDS_MIN} and '
                    f"{ACCESS_RENEW_EXTEND_SECONDS_MAX} seconds (5 minutes to 24 hours inclusive). "
                    "Prefer lifecycle.renewalPolicy."
                ),
            },
        ) from exc
    if n < ACCESS_RENEW_EXTEND_SECONDS_MIN or n > ACCESS_RENEW_EXTEND_SECONDS_MAX:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_PARAMETER,
                "message": (
                    f'Invalid extensions["{key}"]: must be between {ACCESS_RENEW_EXTEND_SECONDS_MIN} and '
                    f"{ACCESS_RENEW_EXTEND_SECONDS_MAX} seconds (5 minutes to 24 hours inclusive), got {n}. "
                    "Prefer lifecycle.renewalPolicy."
                ),
            },
        )


def _validate_annotation_extension_keys(extensions: Dict[str, str]) -> None:
    for key in extensions:
        if not key.startswith(EXTENSIONS_ANNOTATION_PREFIX):
            continue
        suffix = key[len(EXTENSIONS_ANNOTATION_PREFIX):]
        annotation_name = _ANNOTATION_NAME_PREFIX + suffix
        if not suffix or len(annotation_name) > 63 or not _ANNOTATION_NAME_RE.fullmatch(annotation_name):
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": (
                        f"Invalid extension key {key!r}: '{EXTENSIONS_ANNOTATION_PREFIX}<name>' "
                        "must produce a valid Kubernetes annotation name (<= 63 chars, "
                        "alphanumeric start/end with '-', '_', '.')."
                    ),
                },
            )


def validate_extensions(extensions: Optional[Dict[str, str]]) -> None:
    """
    Validate well-known keys in ``extensions`` for sandbox creation.

    Args:
        extensions: Optional opaque extension map from the create request.

    Raises:
        HTTPException: 400 when a known key is present but invalid.
    """
    if not extensions:
        return

    _validate_access_renew_extend_seconds(extensions)
    _validate_annotation_extension_keys(extensions)


def validate_runtime_init_extension(
    extensions: Optional[Dict[str, str]],
    *,
    template_id: Optional[str] = None,
    snapshot_id: Optional[str] = None,
) -> None:
    """Validate ``extensions["bootstrap.execd.runtime-init"]`` value and target source."""
    if not extensions or BOOTSTRAP_EXECD_RUNTIME_INIT_KEY not in extensions:
        return
    raw = extensions[BOOTSTRAP_EXECD_RUNTIME_INIT_KEY]
    if raw != "enable":
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_PARAMETER,
                "message": (
                    f'Invalid extensions["{BOOTSTRAP_EXECD_RUNTIME_INIT_KEY}"]: '
                    "must be 'enable'."
                ),
            },
        )
    has_source = bool((template_id or "").strip()) or bool((snapshot_id or "").strip())
    if not has_source:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_PARAMETER,
                "message": (
                    f'extensions["{BOOTSTRAP_EXECD_RUNTIME_INIT_KEY}"] '
                    "is only supported for templateId and snapshotId creates."
                ),
            },
        )


def validate_renew_policy_conflict(
    lifecycle: Optional["SandboxLifecycle"],
    extensions: Optional[Dict[str, str]],
) -> None:
    """
    Reject declaring the renew policy via both ``lifecycle.renewalPolicy``
    and the deprecated extensions key with different parsed values (400);
    unparseable legacy values stay with ``validate_extensions``.

    Args:
        lifecycle: Optional lifecycle config from the create request.
        extensions: Optional opaque extension map from the create request.

    Raises:
        HTTPException: 400 when both inputs are set with different values.

    TODO(2.0): remove with the legacy request entry (#2289).
    """
    declared = access_renew_extend_seconds_from_lifecycle(lifecycle)
    if declared is None or not extensions:
        return
    raw = extensions.get(ACCESS_RENEW_EXTEND_SECONDS_KEY)
    if raw is None or not str(raw).strip():
        return
    raw_str = str(raw).strip()
    if not _ASCII_DIGITS_RE.fullmatch(raw_str):
        return
    try:
        legacy = int(raw_str)
    except ValueError:
        return
    if legacy != declared:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_PARAMETER,
                "message": (
                    "lifecycle.renewalPolicy.extendSeconds and the deprecated "
                    f'extensions["{ACCESS_RENEW_EXTEND_SECONDS_KEY}"] must match '
                    f"when both are set (values compared after parsing), got "
                    f"{declared} and {legacy}; prefer lifecycle.renewalPolicy."
                ),
            },
        )
