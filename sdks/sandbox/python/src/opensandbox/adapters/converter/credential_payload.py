#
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
#
"""Shared Credential Vault payload serialization and response decoding.

The egress sidecar adapter and the lifecycle (server-routed) adapter send
and receive identical vault JSON, so the request shapes and response decoding
live here and are reused — keeping the two profiles wire-compatible by
construction.
"""

import json
from typing import TypeVar

import httpx
from pydantic import BaseModel, ValidationError

from opensandbox.adapters.converter.response_handler import extract_request_id
from opensandbox.exceptions import SandboxApiException, SandboxError
from opensandbox.models.sandboxes import (
    Credential,
    CredentialBinding,
    CredentialBindingMutationSet,
    CredentialMutationSet,
)

_VaultModelT = TypeVar("_VaultModelT", bound=BaseModel)


def decode_vault_response(
    response: httpx.Response,
    model_cls: type[_VaultModelT],
    *,
    operation: str,
) -> _VaultModelT:
    """Decode and validate a Credential Vault JSON response.

    Maps empty/204 bodies, invalid JSON, and schema mismatches to
    :class:`SandboxApiException` without including raw payloads or Pydantic
    validation details in the exception message (responses may contain secret
    fields).
    """
    status_code = response.status_code
    request_id = extract_request_id(response.headers)
    raw_body = bytes(response.content)
    if status_code == 204 or not raw_body:
        raise SandboxApiException(
            message=f"{operation} failed: empty response",
            status_code=status_code,
            request_id=request_id,
            error=SandboxError(SandboxError.UNEXPECTED_RESPONSE, "Empty response"),
            response_body=raw_body,
        )
    try:
        payload = response.json()
    except (json.JSONDecodeError, UnicodeDecodeError, ValueError, RecursionError) as exc:
        raise SandboxApiException(
            message=f"{operation} failed: invalid JSON response",
            cause=exc,
            status_code=status_code,
            request_id=request_id,
            error=SandboxError(
                SandboxError.UNEXPECTED_RESPONSE, "Invalid JSON response"
            ),
            response_body=raw_body,
        ) from exc
    try:
        return model_cls.model_validate(payload)
    except ValidationError as exc:
        raise SandboxApiException(
            message=f"{operation} failed: unexpected response shape",
            cause=exc,
            status_code=status_code,
            request_id=request_id,
            error=SandboxError(
                SandboxError.UNEXPECTED_RESPONSE, "Unexpected response shape"
            ),
            response_body=raw_body,
        ) from exc


def dump_credentials(items: list[Credential | dict[str, object]]) -> list[dict[str, object]]:
    return [
        Credential.model_validate(item).model_dump(by_alias=True, exclude_none=True)
        for item in items
    ]


def dump_bindings(
    items: list[CredentialBinding | dict[str, object]],
) -> list[dict[str, object]]:
    return [
        CredentialBinding.model_validate(item).model_dump(
            by_alias=True, exclude_none=True
        )
        for item in items
    ]


def dump_credential_mutation_set(
    mutations: CredentialMutationSet | dict[str, object] | None,
) -> dict[str, object] | None:
    if mutations is None:
        return None
    parsed = CredentialMutationSet.model_validate(mutations)
    out: dict[str, object] = {}
    if parsed.add is not None:
        out["add"] = dump_credentials(parsed.add)
    if parsed.replace is not None:
        out["replace"] = dump_credentials(parsed.replace)
    if parsed.delete is not None:
        out["delete"] = list(parsed.delete)
    return out


def dump_binding_mutation_set(
    mutations: CredentialBindingMutationSet | dict[str, object] | None,
) -> dict[str, object] | None:
    if mutations is None:
        return None
    parsed = CredentialBindingMutationSet.model_validate(mutations)
    out: dict[str, object] = {}
    if parsed.add is not None:
        out["add"] = dump_bindings(parsed.add)
    if parsed.replace is not None:
        out["replace"] = dump_bindings(parsed.replace)
    if parsed.delete is not None:
        out["delete"] = list(parsed.delete)
    return out
