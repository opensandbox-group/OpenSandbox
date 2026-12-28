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

"""Helpers for sandbox endpoint authentication."""

from __future__ import annotations

import base64
import hashlib
import hmac
import re
import secrets

from opensandbox_server.config import SecureAccessConfig
from opensandbox_server.services.constants import OPEN_SANDBOX_EGRESS_AUTH_HEADER, OPEN_SANDBOX_SECURE_ACCESS_HEADER

EGRESS_AUTH_TOKEN_BYTES = 24
SECURE_ACCESS_TOKEN_BYTES = 24
FSB_STATIC_TOKEN_TAG = "opensandbox-fsb-secure-v1"
K8S_STATIC_TOKEN_TAG = "opensandbox-k8s-secure-v1"
_SECURE_ACCESS_KEY_ID_RE = re.compile(r"^[0-9a-z]$")


def generate_egress_token() -> str:
    """Return a random URL-safe token for egress endpoint auth."""
    return secrets.token_urlsafe(EGRESS_AUTH_TOKEN_BYTES)


def generate_execd_access_token() -> str:
    """Return a random URL-safe fallback token for execd auth when no signing key file is set."""
    return secrets.token_urlsafe(SECURE_ACCESS_TOKEN_BYTES)


def format_secure_access_annotation(key_id: str) -> str:
    """Format the opensandbox.io/secure-access annotation value ('v1:<key_id>')."""
    if not _SECURE_ACCESS_KEY_ID_RE.fullmatch(key_id):
        raise ValueError(f"Invalid secure_access key_id {key_id!r}.")
    return f"v1:{key_id}"


def parse_secure_access_annotation(raw: str) -> str:
    """Parse 'v1:<key_id>' from opensandbox.io/secure-access, returning key_id."""
    trimmed = raw.strip()
    if not trimmed.startswith("v1:"):
        raise ValueError(f"Invalid secure-access annotation format: {raw!r}")
    key_id = trimmed[3:]
    if not _SECURE_ACCESS_KEY_ID_RE.fullmatch(key_id):
        raise ValueError(f"Invalid secure-access key_id in annotation: {raw!r}")
    return key_id


def derive_static_secure_access_token(
    signing: SecureAccessConfig,
    key_id: str,
    namespace: str,
    resource_name: str,
    sandbox_uid: str,
    *,
    tag: str,
) -> str:
    """Deterministically derive the static OpenSandbox-Secure-Access token."""
    if not tag or not key_id or not namespace or not resource_name or not sandbox_uid:
        raise ValueError("Incomplete sandbox identity or key_id for secure access token derivation.")
    if not _SECURE_ACCESS_KEY_ID_RE.fullmatch(key_id):
        raise ValueError(f"Invalid secure_access key_id {key_id!r}.")
    secret = signing.get_secret_bytes(key_id)
    if secret is None:
        raise ValueError(f"Unknown secure_access key_id {key_id!r}.")
    canonical = f"{tag}\n{namespace}\n{resource_name}\n{sandbox_uid}\n".encode("utf-8")
    mac = hmac.new(secret, canonical, hashlib.sha256).digest()[:SECURE_ACCESS_TOKEN_BYTES]
    return base64.urlsafe_b64encode(mac).rstrip(b"=").decode("ascii")


def build_egress_auth_headers(token: str) -> dict[str, str]:
    """Build endpoint headers for egress auth."""
    return {OPEN_SANDBOX_EGRESS_AUTH_HEADER: token}


def build_secure_access_headers(token: str) -> dict[str, str]:
    """Build endpoint headers for sandbox secure access."""
    return {OPEN_SANDBOX_SECURE_ACCESS_HEADER: token}


def merge_endpoint_headers(
    existing: dict[str, str] | None,
    extra: dict[str, str],
) -> dict[str, str]:
    """Merge auth headers into existing endpoint headers without mutating input."""
    merged: dict[str, str] = dict(existing or {})
    merged.update(extra)
    return merged


__all__ = [
    "EGRESS_AUTH_TOKEN_BYTES",
    "FSB_STATIC_TOKEN_TAG",
    "K8S_STATIC_TOKEN_TAG",
    "SECURE_ACCESS_TOKEN_BYTES",
    "build_egress_auth_headers",
    "build_secure_access_headers",
    "derive_static_secure_access_token",
    "format_secure_access_annotation",
    "generate_egress_token",
    "generate_execd_access_token",
    "merge_endpoint_headers",
    "parse_secure_access_annotation",
]
