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

import hashlib
import hmac
from typing import Any

from itsdangerous import BadSignature, URLSafeTimedSerializer

from app.config import Settings
from app.tenants import get_tenant_by_name


def _serializer(settings: Settings) -> URLSafeTimedSerializer:
    return URLSafeTimedSerializer(settings.bff_session_secret, salt="opensandbox-console")


def encode_session(settings: Settings, payload: dict[str, Any]) -> str:
    return _serializer(settings).dumps(payload)


def decode_session(settings: Settings, token: str) -> dict[str, Any] | None:
    try:
        data = _serializer(settings).loads(token, max_age=settings.bff_session_max_age_seconds)
    except BadSignature:
        return None
    if not isinstance(data, dict):
        return None
    return data


def credential_fingerprint(settings: Settings, credential: str) -> str:
    # The cookie is signed, not encrypted, so it carries a keyed hash of the credential.
    return hmac.new(
        settings.bff_session_secret.encode("utf-8"),
        b"opensandbox-console-credential\0" + credential.encode("utf-8"),
        hashlib.sha256,
    ).hexdigest()


def tenant_session(settings: Settings, tenant: str, namespace: str, api_key: str) -> dict[str, Any]:
    return {
        "role": "tenant",
        "tenant": tenant,
        "namespace": namespace,
        "credential": credential_fingerprint(settings, api_key),
    }


def admin_session(settings: Settings, admin_token: str) -> dict[str, Any]:
    return {"role": "admin", "credential": credential_fingerprint(settings, admin_token)}


def session_credential_is_current(settings: Settings, payload: dict[str, Any]) -> bool:
    """Whether the API key or admin token the session was created with is still configured.

    Sessions are stateless cookies, so this is what ends them when an operator removes a
    tenant API key or rotates BFF_ADMIN_TOKEN. Raises the tenant loader's HTTPException
    when tenants.toml cannot be read.
    """
    fingerprint = payload.get("credential")
    if not isinstance(fingerprint, str):
        return False
    role = payload.get("role")
    if role == "admin":
        candidates: tuple[str, ...] = (settings.bff_admin_token,)
    elif role == "tenant":
        record = get_tenant_by_name(settings.tenants_toml_path, str(payload.get("tenant")))
        if record is None:
            return False
        candidates = record.api_keys or (record.api_key,)
    else:
        return False
    return any(
        hmac.compare_digest(fingerprint, credential_fingerprint(settings, candidate))
        for candidate in candidates
    )
