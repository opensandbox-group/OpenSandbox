# Copyright 2025 The OpenSandbox Authors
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

"""
Shared validation helpers for container-based sandbox services.

These helpers centralize request validation so all container runtimes
enforce the same preconditions before performing runtime-specific work.
"""

from __future__ import annotations

import logging
import re
from datetime import datetime, timedelta, timezone
from typing import TYPE_CHECKING, Dict, List, Optional, Sequence

from fastapi import HTTPException, status

from opensandbox_server.constants import DNS_SUBDOMAIN_PATTERN
from opensandbox_server.services.constants import RESERVED_LABEL_PREFIX, SandboxErrorCodes

if TYPE_CHECKING:
    from opensandbox_server.api.schema import CredentialProxyConfig, NetworkPolicy, OSSFS, PlatformSpec, Volume
    from opensandbox_server.config import EgressConfig, SecureRuntimeConfig

logger = logging.getLogger(__name__)

RESERVED_METADATA_LABEL_PREFIXES = (
    RESERVED_LABEL_PREFIX,
    "batch-sandbox.sandbox.opensandbox.io/",
)


def ensure_entrypoint(entrypoint: Sequence[str]) -> None:
    if not entrypoint:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_ENTRYPOINT,
                "message": "Entrypoint must contain at least one command.",
            },
        )


DNS_SUBDOMAIN_RE = re.compile(DNS_SUBDOMAIN_PATTERN)
LABEL_NAME_RE = re.compile(r"^[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?$")
LABEL_VALUE_RE = re.compile(r"^([A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?)?$")
HOST_PATH_RE = re.compile(r"^(/|[A-Za-z]:[\\/])")


def _normalize_prefix_path(path: str) -> str:
    normalized = path.replace("\\", "/")
    # Windows drive letters are case-insensitive; canonicalize for comparisons.
    if re.match(r"^[A-Za-z]:", normalized):
        normalized = normalized[0].lower() + normalized[1:]
    if len(normalized) > 1 and normalized.endswith("/"):
        return normalized[:-1]
    return normalized


def _is_valid_label_key(key: str) -> bool:
    if "/" in key:
        prefix, name = key.split("/", 1)
        if not prefix or not name:
            return False
        # Kubernetes requires the prefix to be a DNS subdomain <= 253 chars.
        # The name portion is validated separately below (max 63 chars).
        # Note: the total key length (prefix + "/" + name) may exceed 253 chars
        # when the prefix uses its full 253-character allowance; this is valid.
        if len(prefix) > 253:
            return False
        if not DNS_SUBDOMAIN_RE.fullmatch(prefix):
            return False
    else:
        name = key
    if len(name) > 63 or not LABEL_NAME_RE.fullmatch(name):
        return False
    return True


def _is_valid_label_value(value: str) -> bool:
    if len(value) > 63:
        return False
    return bool(LABEL_VALUE_RE.fullmatch(value))


is_valid_label_key = _is_valid_label_key
is_valid_label_value = _is_valid_label_value


def ensure_metadata_labels(metadata: Optional[Dict[str, str]]) -> None:
    """Validate metadata keys/values against Kubernetes label rules."""
    if not metadata:
        return
    for key, value in metadata.items():
        reserved_prefix = next(
            (prefix for prefix in RESERVED_METADATA_LABEL_PREFIXES if key.startswith(prefix)),
            None,
        )
        if reserved_prefix is not None:
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_METADATA_LABEL,
                    "message": (
                        f"Metadata key '{key}' uses the reserved prefix '{reserved_prefix}'. "
                        "Keys under this prefix are managed by the system and cannot be set via metadata."
                    ),
                },
            )
        if not _is_valid_label_key(key):
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_METADATA_LABEL,
                    "message": f"Metadata key '{key}' is invalid: must be either a name or a DNS-subdomain prefix and name separated by /, where the name is up to 63 characters and matches [A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?, and the optional prefix is a valid DNS subdomain up to 253 characters.",
                },
            )
        if not _is_valid_label_value(value):
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_METADATA_LABEL,
                    "message": f"Metadata value '{value}' is invalid: must be 63 characters or less, start/end with an alphanumeric character, and contain only alphanumeric, '-', '_', or '.' characters.",
                },
            )


def ensure_future_expiration(expires_at: datetime) -> datetime:
    """Validate and normalize expiration timestamps to UTC; must be in the future."""
    if expires_at.tzinfo is None:
        normalized = expires_at.replace(tzinfo=timezone.utc)
    else:
        normalized = expires_at.astimezone(timezone.utc)

    if normalized <= datetime.now(timezone.utc):
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_EXPIRATION,
                "message": "New expiration time must be in the future.",
            },
        )

    return normalized


def ensure_valid_port(port: int) -> None:
    if port < 1 or port > 65535:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_PORT,
                "message": "Port must be between 1 and 65535.",
            },
        )


def ensure_timeout_within_limit(timeout_seconds: Optional[int], max_timeout_seconds: Optional[int]) -> None:
    """
    Validate that a requested sandbox TTL does not exceed the configured limit.

    ``timeout_seconds`` of None means manual cleanup; ``max_timeout_seconds``
    of None disables the limit.
    """
    if timeout_seconds is None:
        return

    calculate_expiration_or_raise(datetime.now(timezone.utc), timeout_seconds)

    if max_timeout_seconds is None:
        return

    if timeout_seconds > max_timeout_seconds:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_PARAMETER,
                "message": (
                    f"Sandbox timeout {timeout_seconds}s exceeds configured maximum "
                    f"of {max_timeout_seconds}s."
                ),
            },
        )


def calculate_expiration_or_raise(created_at: datetime, timeout_seconds: int) -> datetime:
    """Compute an expiration timestamp, converting datetime overflow into a 400 error."""
    try:
        return created_at + timedelta(seconds=timeout_seconds)
    except (OverflowError, ValueError) as exc:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_PARAMETER,
                "message": (
                    f"Sandbox timeout {timeout_seconds}s is too large to represent safely."
                ),
            },
        ) from exc


def ensure_platform_valid(platform: Optional["PlatformSpec"]) -> None:
    """
    Validate platform os/arch for the v1 platform contract: os is
    linux/windows, arch is amd64/arm64; values are normalized to lowercase.
    """
    if platform is None:
        return

    supported_os = {"linux", "windows"}
    supported_arch = {"amd64", "arm64"}
    normalized_os = platform.os.strip().lower()
    normalized_arch = platform.arch.strip().lower()

    if normalized_os not in supported_os:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_PARAMETER,
                "message": (
                    f"Unsupported platform.os '{platform.os}'. "
                    f"Supported values: {sorted(supported_os)}."
                ),
            },
        )
    if normalized_arch not in supported_arch:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_PARAMETER,
                "message": (
                    f"Unsupported platform.arch '{platform.arch}'. "
                    f"Supported values: {sorted(supported_arch)}."
                ),
            },
        )
    platform.os = normalized_os
    platform.arch = normalized_arch


VOLUME_NAME_RE = re.compile(r"^[a-z0-9]([-a-z0-9]*[a-z0-9])?$")


def ensure_valid_volume_name(name: str) -> None:
    """Validate that a volume name is a non-empty DNS label of at most 63 chars."""
    if not name:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_VOLUME_NAME,
                "message": "Volume name cannot be empty.",
            },
        )
    if len(name) > 63:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_VOLUME_NAME,
                "message": f"Volume name '{name}' exceeds maximum length of 63 characters.",
            },
        )
    if not VOLUME_NAME_RE.fullmatch(name):
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_VOLUME_NAME,
                "message": f"Volume name '{name}' is not a valid DNS label. Must be lowercase alphanumeric with optional hyphens.",
            },
        )


def ensure_valid_mount_path(mount_path: str) -> None:
    """Validate that a mount path is a non-empty absolute path."""
    if not mount_path:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_MOUNT_PATH,
                "message": "Mount path cannot be empty.",
            },
        )
    if not mount_path.startswith("/"):
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_MOUNT_PATH,
                "message": f"Mount path '{mount_path}' must be an absolute path starting with '/'.",
            },
        )


def ensure_valid_sub_path(sub_path: Optional[str]) -> None:
    """Validate that a subPath is relative and contains no ``..`` traversal."""
    if sub_path is None:
        return

    if not sub_path:
        # Empty string is valid (no subpath)
        return

    # Windows subPath uses '\\' as a separator. Treat it like the host-path
    # check so 'foo\\..\\secret' cannot walk out of the volume root.
    normalized = sub_path.replace("\\", "/")
    if normalized.startswith("/"):
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_SUB_PATH,
                "message": f"SubPath '{sub_path}' must be a relative path, not absolute.",
            },
        )

    parts = normalized.split("/")
    for part in parts:
        if part == "..":
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_SUB_PATH,
                    "message": f"SubPath '{sub_path}' contains path traversal '..' which is not allowed.",
                },
            )


def ensure_valid_host_path(
    path: str,
    allowed_prefixes: Optional[List[str]] = None,
) -> None:
    """Validate that a host path is absolute, normalized, and within allowed prefixes."""
    if not path:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_HOST_PATH,
                "message": "Host path cannot be empty.",
            },
        )

    if not HOST_PATH_RE.match(path):
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_HOST_PATH,
                "message": (
                    f"Host path '{path}' must be an absolute path starting with '/' "
                    "or a Windows drive letter (e.g. 'C:\\' or 'D:/')."
                ),
            },
        )

    # Normalize separators to forward slashes for consistent security checks.
    # Keep checks cross-platform by parsing drive prefixes without relying on
    # os.path.splitdrive behavior of the host OS.
    _path_fwd = path.replace("\\", "/")
    _windows_drive_match = re.match(r"^[A-Za-z]:/", _path_fwd)
    _tail_fwd = _path_fwd[2:] if _windows_drive_match else _path_fwd

    if ".." in _tail_fwd.split("/"):
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_HOST_PATH,
                "message": f"Host path '{path}' contains path traversal component '..'.",
            },
        )

    if "//" in _tail_fwd or (len(_tail_fwd) > 1 and _tail_fwd.endswith("/")):
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_HOST_PATH,
                "message": f"Host path '{path}' is not normalized. Remove redundant slashes.",
            },
        )

    if allowed_prefixes is not None:
        # Normalize separators for cross-platform prefix checks so Windows-style
        # paths can be validated consistently even when server runs on Unix.
        norm_path = _normalize_prefix_path(path)
        is_allowed = any(
            norm_path == _normalize_prefix_path(prefix)
            or norm_path.startswith(_normalize_prefix_path(prefix).rstrip("/") + "/")
            for prefix in allowed_prefixes
        )
        if not is_allowed:
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.HOST_PATH_NOT_ALLOWED,
                    "message": f"Host path '{path}' is not under any allowed prefix. Allowed prefixes: {allowed_prefixes}",
                },
            )


def ensure_valid_pvc_name(claim_name: str) -> None:
    """Validate that a PVC claim name is a valid Kubernetes resource name."""
    if not claim_name:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_PVC_NAME,
                "message": "PVC claim name cannot be empty.",
            },
        )
    if len(claim_name) > 253:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_PVC_NAME,
                "message": f"PVC claim name '{claim_name}' exceeds maximum length of 253 characters.",
            },
        )
    if not DNS_SUBDOMAIN_RE.fullmatch(claim_name):
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_PVC_NAME,
                "message": f"PVC claim name '{claim_name}' is not a valid Kubernetes resource name.",
            },
        )


def ensure_valid_ossfs_volume(ossfs: "OSSFS") -> None:
    if not isinstance(ossfs.bucket, str) or not ossfs.bucket.strip():
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_OSSFS_BUCKET,
                "message": "OSSFS bucket cannot be empty.",
            },
        )

    if not ossfs.endpoint.strip():
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_OSSFS_ENDPOINT,
                "message": "OSSFS endpoint cannot be empty.",
            },
        )

    if ossfs.options is not None:
        for opt in ossfs.options:
            if not isinstance(opt, str) or not opt.strip():
                raise HTTPException(
                    status_code=status.HTTP_400_BAD_REQUEST,
                    detail={
                        "code": SandboxErrorCodes.INVALID_OSSFS_OPTION,
                        "message": "OSSFS options must be non-empty strings.",
                    },
                )
            normalized = opt.strip()
            if normalized.startswith("-"):
                raise HTTPException(
                    status_code=status.HTTP_400_BAD_REQUEST,
                    detail={
                        "code": SandboxErrorCodes.INVALID_OSSFS_OPTION,
                        "message": (
                            "OSSFS options must be raw option payloads without '-' prefix "
                            "(e.g. 'allow_other', 'uid=1000')."
                        ),
                    },
                )

    if not ossfs.access_key_id or not ossfs.access_key_secret:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_OSSFS_CREDENTIALS,
                "message": (
                    "OSSFS inline credentials are required: "
                    "accessKeyId and accessKeySecret must be provided."
                ),
            },
        )


def normalize_network_policy_action(action: Optional[str], field: str) -> str:
    """Normalize action names using the existing Fast Sandbox deny fallback."""
    normalized = (action or "deny").strip().lower() or "deny"
    if normalized not in ("allow", "deny"):
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_PARAMETER,
                "message": f"{field} must be allow or deny.",
            },
        )
    return normalized


def normalize_network_policy_actions(network_policy: Optional["NetworkPolicy"]) -> None:
    """Validate create-time actions before runtime dispatch, preserving omitted defaults."""
    if network_policy is None:
        return
    if network_policy.default_action is not None:
        network_policy.default_action = normalize_network_policy_action(
            network_policy.default_action, "networkPolicy.defaultAction"
        )
    for rule in network_policy.egress:
        rule.action = normalize_network_policy_action(rule.action, "networkPolicy rule action")


def ensure_egress_configured(
    network_policy: Optional["NetworkPolicy"],
    egress_config: Optional["EgressConfig"],
) -> None:
    """Validate that egress.image is configured when network policy is provided."""
    if not network_policy:
        return
    
    egress_image = egress_config.image if egress_config else None
    if not egress_image:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_PARAMETER,
                "message": "egress.image must be configured when networkPolicy is provided.",
            },
        )


def ensure_credential_proxy_configured(
    credential_proxy: Optional["CredentialProxyConfig"],
    network_policy: Optional["NetworkPolicy"],
    egress_config: Optional["EgressConfig"],
) -> None:
    """Require network-layer enforcement when Credential Proxy is enabled."""
    if not credential_proxy or not credential_proxy.enabled:
        return

    egress_mode = egress_config.mode if egress_config else None
    if egress_mode != "dns+nft":
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_PARAMETER,
                "message": 'credentialProxy.enabled requires server [egress].mode = "dns+nft".',
            },
        )

    default_action = (
        (network_policy.default_action or "deny").strip().lower()
        if network_policy
        else "deny"
    )
    if default_action != "deny":
        logger.warning(
            f"credentialProxy.enabled with networkPolicy.defaultAction={default_action} "
            "is allowed for backward compatibility but is deprecated and may "
            "allow credential destination bypass; use defaultAction=deny"
        )


_GVISOR_NAT_INCOMPATIBLE_RUNTIMES = frozenset({"gvisor"})


def ensure_egress_runtime_compatible(
    network_policy: Optional["NetworkPolicy"],
    secure_runtime: Optional["SecureRuntimeConfig"] = None,
    effective_runtime_class: Optional[str] = None,
    *,
    egress_required: bool = False,
    metadata_isolation_required: bool = False,
) -> None:
    """
    Reject egress attachment when the secure runtime cannot run the egress sidecar.
    """
    runtime_type = None
    if secure_runtime is not None and secure_runtime.type:
        runtime_type = secure_runtime.type
    elif effective_runtime_class:
        runtime_type = effective_runtime_class
    if metadata_isolation_required and runtime_type in _GVISOR_NAT_INCOMPATIBLE_RUNTIMES:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_PARAMETER,
                "message": (
                    "metadata isolation is required, but this OpenSandbox release has no "
                    "supported metadata isolation path for gVisor. Use a compatible "
                    "runtime or configure an upstream-supported metadata control."
                ),
            },
        )
    if not network_policy and not egress_required:
        return
    if not runtime_type:
        return
    if runtime_type in _GVISOR_NAT_INCOMPATIBLE_RUNTIMES:
        if egress_required and not network_policy:
            message = (
                f"egress forward mode is not compatible with runtime '{runtime_type}': "
                "gVisor does not support the nftables rules required by the egress sidecar. "
                "Use a compatible runtime (e.g. kata)."
            )
        else:
            message = (
                f"networkPolicy is not compatible with runtime '{runtime_type}': "
                f"gVisor does not support the nftables rules required by the egress sidecar. "
                f"Use a compatible runtime (e.g. kata) or remove networkPolicy."
            )
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": SandboxErrorCodes.INVALID_PARAMETER,
                "message": message,
            },
        )


def ensure_volumes_valid(
    volumes: Optional[List["Volume"]],
    allowed_host_prefixes: Optional[List[str]] = None,
) -> None:
    """Validate a list of volume definitions (unique names, one backend each)."""
    if volumes is None or len(volumes) == 0:
        return

    seen_names: set[str] = set()
    for volume in volumes:
        if volume.name in seen_names:
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.DUPLICATE_VOLUME_NAME,
                    "message": f"Duplicate volume name '{volume.name}'. Each volume must have a unique name.",
                },
            )
        seen_names.add(volume.name)

        ensure_valid_volume_name(volume.name)
        ensure_valid_mount_path(volume.mount_path)
        ensure_valid_sub_path(volume.sub_path)

        backends_specified = sum([
            volume.host is not None,
            volume.pvc is not None,
            volume.ossfs is not None,
        ])

        if backends_specified == 0:
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_VOLUME_BACKEND,
                    "message": (
                        f"Volume '{volume.name}' must specify exactly one backend "
                        "(host, pvc, ossfs), but none was provided."
                    ),
                },
            )

        if backends_specified > 1:
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_VOLUME_BACKEND,
                    "message": (
                        f"Volume '{volume.name}' must specify exactly one backend "
                        "(host, pvc, ossfs), but multiple were provided."
                    ),
                },
            )

        if volume.host is not None:
            ensure_valid_host_path(volume.host.path, allowed_host_prefixes)

        if volume.pvc is not None:
            ensure_valid_pvc_name(volume.pvc.claim_name)

        if volume.ossfs is not None:
            ensure_valid_ossfs_volume(volume.ossfs)


def parse_metadata_query(
    metadata: Optional[str],
    *,
    keep_empty: bool = False,
) -> Optional[Dict[str, str]]:
    """Parse URL-encoded metadata filter query string (`key=value&k2=v2`) into a dict."""
    if not metadata:
        return None
    from urllib.parse import parse_qsl

    try:
        parsed = dict(parse_qsl(metadata, keep_blank_values=True, strict_parsing=True))
    except ValueError as exc:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail={
                "code": "INVALID_METADATA_FORMAT",
                "message": f"Invalid metadata format: {exc}",
            },
        ) from exc
    if not parsed and not keep_empty:
        return None
    return parsed


__all__ = [
    "RESERVED_METADATA_LABEL_PREFIXES",
    "calculate_expiration_or_raise",
    "ensure_credential_proxy_configured",
    "ensure_egress_configured",
    "ensure_egress_runtime_compatible",
    "ensure_entrypoint",
    "ensure_future_expiration",
    "ensure_metadata_labels",
    "ensure_platform_valid",
    "ensure_timeout_within_limit",
    "ensure_valid_host_path",
    "ensure_valid_mount_path",
    "ensure_valid_ossfs_volume",
    "ensure_valid_port",
    "ensure_valid_pvc_name",
    "ensure_valid_sub_path",
    "ensure_valid_volume_name",
    "ensure_volumes_valid",
    "is_valid_label_key",
    "is_valid_label_value",
    "normalize_network_policy_action",
    "normalize_network_policy_actions",
    "parse_metadata_query",
]
