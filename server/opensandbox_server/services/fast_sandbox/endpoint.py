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

import base64
import hashlib
import hmac
import re
import time
import unicodedata

from fastapi import HTTPException

from opensandbox_server.api.schema import Endpoint
from opensandbox_server.config import (
    GATEWAY_ROUTE_MODE_HEADER,
    GATEWAY_ROUTE_MODE_URI,
    GATEWAY_ROUTE_MODE_WILDCARD,
    INGRESS_MODE_GATEWAY,
    IngressConfig,
    SecureAccessConfig,
)
from opensandbox_server.services.constants import (
    OPEN_SANDBOX_INGRESS_HEADER,
    SandboxErrorCodes,
)
from opensandbox_server.services.signing import (
    MAX_UINT64,
    build_canonical_bytes,
    compute_signature,
    encode_expires_b36,
)

_FSB_STATIC_TOKEN_TAG = "opensandbox-fsb-secure-v1"
_FSB_STATIC_TOKEN_BYTES = 24
_FSB_WILDCARD_ID_RE = re.compile(r"fsb-[a-z0-9](?:[a-z0-9-]*[a-z0-9])?")
_FSB_SECURE_ACCESS_KEY_ID_RE = re.compile(r"^[0-9a-z]$")


def format_secure_access_annotation(key_id: str) -> str:
    """Format the opensandbox.io/secure-access annotation value ('v1:<key_id>')."""
    if not _FSB_SECURE_ACCESS_KEY_ID_RE.fullmatch(key_id):
        raise ValueError(f"Invalid secure_access key_id {key_id!r}.")
    return f"v1:{key_id}"


def parse_secure_access_annotation(raw: str) -> str:
    """Parse 'v1:<key_id>' from opensandbox.io/secure-access, returning key_id."""
    trimmed = raw.strip()
    if not trimmed.startswith("v1:"):
        raise ValueError(f"Invalid secure-access annotation format: {raw!r}")
    key_id = trimmed[3:]
    if not _FSB_SECURE_ACCESS_KEY_ID_RE.fullmatch(key_id):
        raise ValueError(f"Invalid secure-access key_id in annotation: {raw!r}")
    return key_id


def derive_static_secure_access_token(
    signing: SecureAccessConfig,
    key_id: str,
    namespace: str,
    sandbox_id: str,
    sandbox_uid: str,
) -> str:
    """Deterministically derive the static OpenSandbox-Secure-Access token for a Fast Sandbox."""
    if not key_id or not namespace or not sandbox_id or not sandbox_uid:
        raise ValueError("Incomplete sandbox identity or key_id for secure access token derivation.")
    secret = signing.get_secret_bytes(key_id)
    if secret is None:
        raise ValueError(f"Unknown secure_access key_id {key_id!r}.")
    canonical = f"{_FSB_STATIC_TOKEN_TAG}\n{namespace}\n{sandbox_id}\n{sandbox_uid}\n".encode("utf-8")
    mac = hmac.new(secret, canonical, hashlib.sha256).digest()[:_FSB_STATIC_TOKEN_BYTES]
    return base64.urlsafe_b64encode(mac).rstrip(b"=").decode("ascii")


def _validate_expires(expires: int, now_unix: int | None = None) -> str:
    if expires < 0:
        raise HTTPException(
            status_code=400,
            detail={
                "code": SandboxErrorCodes.INVALID_PARAMETER,
                "message": "expires must be a non-negative Unix timestamp (uint64).",
            },
        )
    now = int(time.time()) if now_unix is None else now_unix
    if expires <= now:
        raise HTTPException(
            status_code=400,
            detail={
                "code": SandboxErrorCodes.INVALID_PARAMETER,
                "message": f"expires ({expires}) must be greater than current time ({now}).",
            },
        )
    if expires > MAX_UINT64:
        raise HTTPException(
            status_code=400,
            detail={
                "code": SandboxErrorCodes.INVALID_PARAMETER,
                "message": "expires exceeds uint64 maximum value.",
            },
        )
    return encode_expires_b36(expires)


def build_endpoint(
    ingress: IngressConfig | None,
    namespace: str,
    sandbox_id: str,
    port: int,
    expires: int | None = None,
    *,
    now_unix: int | None = None,
) -> Endpoint:
    if not 1 <= port <= 65535 or any(
        not value or any(unicodedata.category(char) == "Cc" for char in value)
        for value in (namespace, sandbox_id)
    ):
        raise HTTPException(
            status_code=400,
            detail={
                "code": SandboxErrorCodes.INVALID_PARAMETER,
                "message": "Fsb endpoints require valid namespace, sandbox ID and port.",
            },
        )
    expires_b36 = _validate_expires(expires, now_unix=now_unix) if expires is not None else None
    if (
        ingress is not None
        and ingress.mode == INGRESS_MODE_GATEWAY
        and ingress.gateway is not None
        and ingress.gateway.route.mode == GATEWAY_ROUTE_MODE_WILDCARD
    ):
        if expires_b36 is not None:
            signing = ingress.secure_access
            if signing is None:
                raise HTTPException(
                    status_code=400,
                    detail={
                        "code": SandboxErrorCodes.INVALID_PARAMETER,
                        "message": "Signed endpoints require ingress.secure_access signing keys.",
                    },
                )
            canonical = build_canonical_bytes(sandbox_id, port, expires_b36)
            signature = compute_signature(
                signing.get_active_secret_bytes(), signing.active_key, canonical
            )
            label = f"{sandbox_id}-{port}-{expires_b36}-{signature}"
        else:
            label = f"{sandbox_id}-{port}"
        if len(label) > 63 or not _FSB_WILDCARD_ID_RE.fullmatch(sandbox_id):
            raise HTTPException(
                status_code=400,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": "Fsb wildcard endpoints require a DNS-safe fsb- sandbox ID and a route label of at most 63 characters.",
                },
            )
        return Endpoint(endpoint=f"{label}.{ingress.gateway.address[2:]}")
    if (
        ingress is None
        or ingress.mode != INGRESS_MODE_GATEWAY
        or ingress.gateway is None
        or ingress.gateway.route.mode not in (GATEWAY_ROUTE_MODE_HEADER, GATEWAY_ROUTE_MODE_URI)
        or ingress.secure_access is None
    ):
        raise HTTPException(
            status_code=400,
            detail={
                "code": SandboxErrorCodes.INVALID_PARAMETER,
                "message": (
                    "Fsb endpoints require an ingress gateway with header or uri routing "
                    "and secure_access signing keys."
                ),
            },
        )
    signing = ingress.secure_access
    if expires_b36 is not None:
        canonical = (
            f"opensandbox-fsb-route-v2\n{namespace}\n{sandbox_id}\n{port}\n{expires_b36}\n".encode()
        )
        mac = hmac.new(signing.get_active_secret_bytes(), canonical, hashlib.sha256).digest()[:16]
        encoded_namespace, encoded_sandbox, encoded_mac = (
            base64.urlsafe_b64encode(value).rstrip(b"=").decode("ascii")
            for value in (namespace.encode(), sandbox_id.encode(), mac)
        )
        scope = f"f2.{encoded_namespace}.{encoded_sandbox}.{port}.{expires_b36}.{signing.active_key}.{encoded_mac}"
    else:
        canonical = f"opensandbox-fsb-route-v1\n{namespace}\n{sandbox_id}\n{port}\n".encode()
        mac = hmac.new(signing.get_active_secret_bytes(), canonical, hashlib.sha256).digest()[:16]
        encoded_namespace, encoded_sandbox, encoded_mac = (
            base64.urlsafe_b64encode(value).rstrip(b"=").decode("ascii")
            for value in (namespace.encode(), sandbox_id.encode(), mac)
        )
        scope = f"f1.{encoded_namespace}.{encoded_sandbox}.{port}.{signing.active_key}.{encoded_mac}"
    if ingress.gateway.route.mode == GATEWAY_ROUTE_MODE_HEADER:
        return Endpoint(
            endpoint=ingress.gateway.address,
            headers={OPEN_SANDBOX_INGRESS_HEADER: scope},
        )
    return Endpoint(endpoint=f"{ingress.gateway.address.rstrip('/')}/{scope}")
