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

"""Credential-vault resolver caller authentication (ES512 verification side).

Primary entry point: :class:`CredentialVaultCallerAuth` — one instance per
resolver process, one :meth:`CredentialVaultCallerAuth.verify_caller` call
per resolve request.
"""

from .client import CredentialVaultCallerAuth
from .jwks import (
    DEFAULT_CACHE_CAP,
    DEFAULT_MAX_CACHE_AGE_SECONDS,
    DEFAULT_NEGATIVE_TTL_SECONDS,
    JWKSClient,
    JWKSFetchError,
    Transport,
)
from .verifier import (
    CREDENTIAL_HEADER,
    DEFAULT_ALLOWED_ALGS,
    DEFAULT_ISSUER,
    LEEWAY_SECONDS,
    MAX_POOL_NAME_LEN,
    POOL_KID_RE,
    SIDECAR_KID_RE,
    TTL_MAX_SECONDS,
    ParsedKid,
    ParsedPoolKid,
    ParsedSidecarKid,
    VerifierConfig,
    VerifyError,
    canonical_resolver_audience,
    is_valid_kid,
    parse_kid,
    verify_credential,
)

__all__ = [
    "CREDENTIAL_HEADER",
    "CredentialVaultCallerAuth",
    "DEFAULT_ALLOWED_ALGS",
    "DEFAULT_CACHE_CAP",
    "DEFAULT_ISSUER",
    "DEFAULT_MAX_CACHE_AGE_SECONDS",
    "DEFAULT_NEGATIVE_TTL_SECONDS",
    "JWKSClient",
    "JWKSFetchError",
    "LEEWAY_SECONDS",
    "MAX_POOL_NAME_LEN",
    "POOL_KID_RE",
    "ParsedKid",
    "ParsedPoolKid",
    "ParsedSidecarKid",
    "SIDECAR_KID_RE",
    "TTL_MAX_SECONDS",
    "Transport",
    "VerifyError",
    "VerifierConfig",
    "canonical_resolver_audience",
    "is_valid_kid",
    "parse_kid",
    "verify_credential",
]
