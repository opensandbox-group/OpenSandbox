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

"""Public RFC 7517 JWKS endpoint for ES512 resolver caller authentication."""

from __future__ import annotations

import logging
from typing import Optional

from fastapi import APIRouter, HTTPException, Request

from opensandbox_server.services.jwks import JWKSBackendError

logger = logging.getLogger(__name__)

router = APIRouter(tags=["Credential Vault"])


def _service(request: Request):
    service = getattr(request.app.state, "jwks_service", None)
    if service is None:
        raise HTTPException(status_code=501, detail="jwks publication is not configured")
    return service


@router.get(
    "/credential-vault/jwks/{kid}",
    responses={
        200: {"description": "RFC 7517 JWK Set containing the single EC P-521 public key"},
        404: {"description": "Unknown or off-grammar kid"},
        501: {"description": "JWKS publication is not configured on this server"},
        503: {"description": "Transient backend failure; retry later"},
    },
)
def get_jwk(kid: str, request: Request) -> dict:
    """Publish one egress caller-authentication public key in RFC 7517 JWKS shape."""
    try:
        jwks: Optional[dict] = _service(request).get_jwks(kid)
    except JWKSBackendError:
        logger.warning("jwks lookup failed", exc_info=True)
        raise HTTPException(
            status_code=503, detail="jwks backend temporarily unavailable"
        ) from None
    if jwks is None:
        raise HTTPException(status_code=404, detail="unknown kid")
    return jwks
