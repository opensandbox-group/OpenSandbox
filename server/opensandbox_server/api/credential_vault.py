# Copyright 2026 The OpenSandbox Authors
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at http://www.apache.org/licenses/LICENSE-2.0

"""Server-routed Credential Vault API (OSEP-0022), dual-mode like networkpolicy.

``fsb-`` sandboxes relay to the egress-held vault over the FastPath handler
relay (FastSandboxService); every other backend proxies the sidecar's
``/credential-vault`` surface (18080, ``internal=True`` so the egress-auth
token rides along), preserving ``specs/egress-api.yaml`` semantics verbatim.
"""

import asyncio
from urllib.parse import quote

from fastapi import APIRouter, HTTPException, Request, status
from fastapi.responses import Response

from opensandbox_server.api import lifecycle
from opensandbox_server.api.proxy import _proxy_http_request
from opensandbox_server.api.schema import (
    CredentialBindingListResponse,
    CredentialBindingMetadata,
    CredentialListResponse,
    CredentialMetadata,
    CredentialVaultCreateRequest,
    CredentialVaultMutationRequest,
    CredentialVaultState,
)
from opensandbox_server.config import get_config
from opensandbox_server.services.composite_service import CompositeSandboxService
from opensandbox_server.services.constants import SandboxErrorCodes
from opensandbox_server.services.fast_sandbox import FastSandboxService
from opensandbox_server.services.helpers import is_egress_forward_mode

router = APIRouter(tags=["Sandboxes"])


def _fsb_service():
    service = lifecycle.sandbox_service
    if not isinstance(service, (FastSandboxService, CompositeSandboxService)):
        raise HTTPException(
            404,
            detail={
                "code": SandboxErrorCodes.FSB_SANDBOX_NOT_FOUND,
                "message": "Fsb sandbox not found.",
            },
        )
    return service


def _reject_in_forward_mode() -> None:
    """Forward mode (OSEP-0030) disables local MITM and Credential Vault endpoints."""
    if is_egress_forward_mode(get_config().egress):
        raise HTTPException(
            400,
            detail={
                "code": SandboxErrorCodes.INVALID_PARAMETER,
                "message": (
                    'Credential Vault operations are not supported when egress.mode = "forward"; '
                    "outbound traffic is forwarded to the upstream gateway without local MITM."
                ),
            },
        )


def _reject_if_no_egress_sidecar(sandbox_id: str) -> None:
    uses_cp = getattr(lifecycle.sandbox_service, "uses_control_plane_egress_routing", None)
    if callable(uses_cp) and uses_cp(sandbox_id) is True:
        raise HTTPException(
            status_code=status.HTTP_501_NOT_IMPLEMENTED,
            detail={
                "code": SandboxErrorCodes.API_NOT_SUPPORTED,
                "message": (
                    "Credential Vault is not supported for sandboxes without a "
                    "sandbox-side egress sidecar."
                ),
            },
        )


def _quote_segment(name: str) -> str:
    return quote(name, safe="")


@router.post("/sandboxes/{sandbox_id}/credential-vault", status_code=201, response_model=CredentialVaultState, response_model_exclude_none=True)
async def create_credential_vault(
    request: Request, sandbox_id: str, body: CredentialVaultCreateRequest
):
    """Create the initial Credential Vault revision (create-only)."""
    _reject_in_forward_mode()
    if sandbox_id.startswith("fsb-"):
        return await asyncio.to_thread(_fsb_service().create_credential_vault, sandbox_id, body)
    _reject_if_no_egress_sidecar(sandbox_id)
    return await _proxy_http_request(request, sandbox_id, 18080, "credential-vault", internal=True)


@router.get("/sandboxes/{sandbox_id}/credential-vault", response_model=CredentialVaultState, response_model_exclude_none=True)
async def get_credential_vault(request: Request, sandbox_id: str):
    """Sanitized Credential Vault state (values never appear)."""
    _reject_in_forward_mode()
    if sandbox_id.startswith("fsb-"):
        return await asyncio.to_thread(_fsb_service().get_credential_vault, sandbox_id)
    _reject_if_no_egress_sidecar(sandbox_id)
    return await _proxy_http_request(request, sandbox_id, 18080, "credential-vault", internal=True)


@router.patch("/sandboxes/{sandbox_id}/credential-vault", response_model=CredentialVaultState, response_model_exclude_none=True)
async def patch_credential_vault(
    request: Request, sandbox_id: str, body: CredentialVaultMutationRequest
):
    """Atomically mutate credentials and bindings (server-side merge commit)."""
    _reject_in_forward_mode()
    if sandbox_id.startswith("fsb-"):
        return await asyncio.to_thread(_fsb_service().patch_credential_vault, sandbox_id, body)
    _reject_if_no_egress_sidecar(sandbox_id)
    return await _proxy_http_request(request, sandbox_id, 18080, "credential-vault", internal=True)


@router.delete("/sandboxes/{sandbox_id}/credential-vault", status_code=204)
async def delete_credential_vault(request: Request, sandbox_id: str):
    _reject_in_forward_mode()
    if sandbox_id.startswith("fsb-"):
        await asyncio.to_thread(_fsb_service().delete_credential_vault, sandbox_id)
        return Response(status_code=204)
    _reject_if_no_egress_sidecar(sandbox_id)
    return await _proxy_http_request(request, sandbox_id, 18080, "credential-vault", internal=True)


@router.get("/sandboxes/{sandbox_id}/credential-vault/credentials", response_model=CredentialListResponse, response_model_exclude_none=True)
async def list_credential_vault_credentials(request: Request, sandbox_id: str):
    _reject_in_forward_mode()
    if sandbox_id.startswith("fsb-"):
        return await asyncio.to_thread(
            _fsb_service().list_credential_vault_credentials, sandbox_id
        )
    _reject_if_no_egress_sidecar(sandbox_id)
    return await _proxy_http_request(
        request, sandbox_id, 18080, "credential-vault/credentials", internal=True
    )


@router.get("/sandboxes/{sandbox_id}/credential-vault/credentials/{credential_name}", response_model=CredentialMetadata, response_model_exclude_none=True)
async def get_credential_vault_credential(
    request: Request, sandbox_id: str, credential_name: str
):
    _reject_in_forward_mode()
    if sandbox_id.startswith("fsb-"):
        return await asyncio.to_thread(
            _fsb_service().get_credential_vault_credential, sandbox_id, credential_name
        )
    _reject_if_no_egress_sidecar(sandbox_id)
    return await _proxy_http_request(
        request,
        sandbox_id,
        18080,
        f"credential-vault/credentials/{_quote_segment(credential_name)}",
        internal=True,
    )


@router.get("/sandboxes/{sandbox_id}/credential-vault/bindings", response_model=CredentialBindingListResponse, response_model_exclude_none=True)
async def list_credential_vault_bindings(request: Request, sandbox_id: str):
    _reject_in_forward_mode()
    if sandbox_id.startswith("fsb-"):
        return await asyncio.to_thread(_fsb_service().list_credential_vault_bindings, sandbox_id)
    _reject_if_no_egress_sidecar(sandbox_id)
    return await _proxy_http_request(
        request, sandbox_id, 18080, "credential-vault/bindings", internal=True
    )


@router.get("/sandboxes/{sandbox_id}/credential-vault/bindings/{binding_name}", response_model=CredentialBindingMetadata, response_model_exclude_none=True)
async def get_credential_vault_binding(request: Request, sandbox_id: str, binding_name: str):
    _reject_in_forward_mode()
    if sandbox_id.startswith("fsb-"):
        return await asyncio.to_thread(
            _fsb_service().get_credential_vault_binding, sandbox_id, binding_name
        )
    _reject_if_no_egress_sidecar(sandbox_id)
    return await _proxy_http_request(
        request,
        sandbox_id,
        18080,
        f"credential-vault/bindings/{_quote_segment(binding_name)}",
        internal=True,
    )
