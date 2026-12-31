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

"""Offline ES512 verification of OpenSandbox egress caller credentials (OSEP-0025).

Delegates JWS header parsing, RFC 7517 EC P-521 JWK loading, and RFC 7518
132-byte IEEE P1363 ES512 verification to PyJWT while enforcing OSEP-0025's
strict header allowlist, kid grammar, scope binding, and 15m TTL policy.
"""

from __future__ import annotations

import re
from collections.abc import Mapping
from dataclasses import dataclass
from typing import Any
from urllib.parse import quote, urlsplit

try:
    import jwt
    from cryptography.hazmat.primitives.asymmetric import ec
except ImportError as exc:  # pragma: no cover
    raise ImportError(
        "Install opensandbox[resolver-auth] to use opensandbox.resolver_auth"
    ) from exc

#: The single header carrying the compact ES512 JWT.
CREDENTIAL_HEADER = "OpenSandbox-Egress-Credential"

#: Default platform issuer matched against the JWT ``iss`` claim.
DEFAULT_ISSUER = "opensandbox"

#: Supported algorithms (closed static set).
_SUPPORTED_ALGS = frozenset({"ES512"})

#: Default static closed algorithm allowlist.
DEFAULT_ALLOWED_ALGS = frozenset({"ES512"})

#: ``typ`` header, when present, must be exactly this.
TYP = "JWT"

#: Verification clock leeway in seconds.
LEEWAY_SECONDS = 30

#: Maximum ``exp - iat`` window in seconds (15 minutes).
TTL_MAX_SECONDS = 900

#: Only these JWS header parameters are accepted; ``jku``/``x5u``/``jwk``/``crit`` are rejected.
_ALLOWED_HEADER_PARAMS = frozenset({"alg", "kid", "typ"})

#: Sidecar kid grammar: ``sbx.<scope>.<sandboxId>.<incarnation>``.
SIDECAR_KID_RE = re.compile(r"^sbx\.([a-z0-9-]+)\.([a-z0-9-]+)\.([a-z0-9]{8,16})$")

#: Fast Sandbox pool kid grammar: ``pool.<pool>.v<N>`` (allows dotted DNS-subdomain pool names).
POOL_KID_RE = re.compile(
    r"^pool\.([a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)*)\.v([1-9][0-9]*)$"
)

#: RFC 1123 DNS-subdomain max length for ``<pool>``.
MAX_POOL_NAME_LEN = 253

_LOOPBACK_HOSTS = frozenset({"localhost", "127.0.0.1", "::1"})


@dataclass(frozen=True)
class ParsedSidecarKid:
    raw: str
    scope: str
    sandbox_id: str
    incarnation: str


@dataclass(frozen=True)
class ParsedPoolKid:
    raw: str
    pool: str
    version: str


ParsedKid = ParsedSidecarKid | ParsedPoolKid


def parse_kid(kid: str) -> ParsedKid | None:
    """Validate and parse an OSEP-0025 ``kid`` locally before any HTTP call."""
    if not isinstance(kid, str):
        return None
    m = SIDECAR_KID_RE.fullmatch(kid)
    if m is not None:
        return ParsedSidecarKid(
            raw=kid,
            scope=m.group(1),
            sandbox_id=m.group(2),
            incarnation=m.group(3),
        )
    m = POOL_KID_RE.fullmatch(kid)
    if m is not None:
        pool = m.group(1)
        if len(pool) > MAX_POOL_NAME_LEN:
            return None
        return ParsedPoolKid(raw=kid, pool=pool, version=f"v{m.group(2)}")
    return None


def is_valid_kid(kid: str) -> bool:
    return parse_kid(kid) is not None


def canonical_resolver_audience(endpoint: str) -> str:
    """Derive the canonical OSEP-0025 ``aud`` string from a resolver endpoint URI.

    Format: ``credential-resolver@<scheme>://<lowercase-host>[:<non-default-port>][<path-prefix>]``
    Default ports (``:443`` for https, ``:80`` for http), bare ``/``, and trailing
    slashes are omitted.
    """
    trimmed = endpoint.strip()
    parsed = urlsplit(trimmed)
    scheme = parsed.scheme.lower()
    if scheme not in ("https", "http"):
        raise ValueError(f"Unsupported resolver endpoint scheme: {parsed.scheme!r}")
    if parsed.username is not None or parsed.password is not None:
        raise ValueError("Resolver endpoint must not carry userinfo")
    if parsed.query or parsed.fragment:
        raise ValueError("Resolver endpoint must not carry query or fragment")
    hostname = (parsed.hostname or "").lower()
    if not hostname:
        raise ValueError(f"Resolver endpoint missing host: {endpoint!r}")
    if scheme == "http" and hostname not in _LOOPBACK_HOSTS:
        raise ValueError(
            f"Plaintext http:// resolver endpoint must target loopback: {endpoint!r}"
        )
    port = parsed.port
    omit_port = (scheme == "https" and port == 443) or (scheme == "http" and port == 80)
    host_display = f"[{hostname}]" if ":" in hostname else hostname
    authority = (
        f"{host_display}:{port}" if port is not None and not omit_port else host_display
    )
    path_prefix = quote(parsed.path, safe="/:@!$&'()*+,;=-._~%").rstrip("/")
    return f"credential-resolver@{scheme}://{authority}{path_prefix}"


class VerifyError(Exception):
    """A caller credential failed verification; ``code`` is the stable reason.

    Map every failure to HTTP 401.
    """

    def __init__(self, code: str, detail: str = "") -> None:
        super().__init__(f"{code}: {detail}" if detail else code)
        self.code = code
        self.detail = detail


@dataclass(frozen=True)
class VerifierConfig:
    """Resolver-side verification configuration (OSEP-0025)."""

    jwks_base: str
    expected_issuer: str = DEFAULT_ISSUER
    #: Canonical audience (``credential-resolver@<scheme>://<host>[:<port>][<prefix>]``).
    expected_audience: str = ""
    #: Optional allowlist of Fast Sandbox pool names for ``pool.*`` keys.
    allowed_pools: frozenset[str] | None = None
    #: Static closed algorithm allowlist (defaults to ``{"ES512"}``).
    allowed_algs: frozenset[str] = DEFAULT_ALLOWED_ALGS

    def __post_init__(self) -> None:
        if not self.allowed_algs or not self.allowed_algs.issubset(_SUPPORTED_ALGS):
            raise ValueError(
                f"allowed_algs must be a non-empty subset of {sorted(_SUPPORTED_ALGS)}, "
                f"got {sorted(self.allowed_algs)}"
            )


def _load_public_pyjwk(
    jwk: Mapping[str, Any], *, expected_kid: str, expected_alg: str
) -> jwt.PyJWK:
    if "d" in jwk:
        raise VerifyError("unknown_kid", "public JWK must not carry private coordinate d")
    if (
        jwk.get("kty") != "EC"
        or jwk.get("crv") != "P-521"
        or jwk.get("use") != "sig"
        or jwk.get("alg") != expected_alg
        or jwk.get("kid") != expected_kid
    ):
        raise VerifyError(
            "unknown_kid",
            "JWK does not match EC/P-521/sig and header alg/kid",
        )
    try:
        pyjwk = jwt.PyJWK.from_dict(dict(jwk), algorithm=expected_alg)
    except Exception as exc:
        raise VerifyError("unknown_kid", "JWK is not a valid EC P-521 public key") from exc
    if not isinstance(pyjwk.key, ec.EllipticCurvePublicKey) or not isinstance(
        pyjwk.key.curve, ec.SECP521R1
    ):
        raise VerifyError("unknown_kid", "JWK key is not EC P-521")
    return pyjwk


def precheck_credential_header(
    credential: str,
    *,
    document_subject: str,
    config: VerifierConfig,
) -> tuple[str, ParsedKid]:
    """Validate unverified JWS header and kid scope locally before any JWKS fetch.

    Rejects disallowed algorithms, unexpected header parameters, malformed kids,
    disallowed pools, and mismatched sidecar subjects without issuing HTTP calls
    or polluting the negative cache.
    """
    if not isinstance(credential, str):
        raise VerifyError("signature", "credential is not a string")
    try:
        header = jwt.get_unverified_header(credential)
    except jwt.PyJWTError as exc:
        raise VerifyError("signature", "credential header is not decodable") from exc

    alg = header.get("alg")
    if not isinstance(alg, str) or alg not in config.allowed_algs:
        raise VerifyError(
            "alg_pinned",
            f"alg {alg!r} is not in allowed_algs {sorted(config.allowed_algs)}",
        )

    typ = header.get("typ")
    if typ is not None and typ != TYP:
        raise VerifyError("typ_invalid", f"typ {typ!r} is not {TYP}")

    kid = header.get("kid")
    if not isinstance(kid, str) or not kid:
        raise VerifyError("kid_missing", "header carries no kid")
    parsed_kid = parse_kid(kid)
    if parsed_kid is None:
        raise VerifyError(
            "kid_grammar", "kid does not match the platform identifier grammar"
        )

    unknown = set(header) - _ALLOWED_HEADER_PARAMS
    if unknown:
        raise VerifyError(
            "header_parameter", f"unexpected header parameters: {sorted(unknown)}"
        )

    if not config.expected_audience:
        raise VerifyError("audience", "expected_audience is not configured")

    if isinstance(parsed_kid, ParsedSidecarKid):
        if parsed_kid.sandbox_id != document_subject:
            raise VerifyError(
                "kid_scope_mismatch",
                f"sidecar kid sandboxId {parsed_kid.sandbox_id!r} != document_subject {document_subject!r}",
            )
    elif isinstance(parsed_kid, ParsedPoolKid):
        if config.allowed_pools is not None and parsed_kid.pool not in config.allowed_pools:
            raise VerifyError(
                "pool_not_allowed",
                f"pool {parsed_kid.pool!r} is not in allowed_pools",
            )

    return alg, parsed_kid


def verify_credential(
    credential: str,
    *,
    jwk: Mapping[str, Any] | None,
    document_subject: str,
    config: VerifierConfig,
    now: int,
) -> str:
    """Verify one ``OpenSandbox-Egress-Credential`` ES512 compact JWT via PyJWT.

    Returns the egress-attested subject (JWT ``sub``). Raises :class:`VerifyError`
    on any failure; callers map every failure to HTTP 401.
    """
    alg, parsed_kid = precheck_credential_header(
        credential,
        document_subject=document_subject,
        config=config,
    )
    kid = parsed_kid.raw

    if jwk is None:
        raise VerifyError("unknown_kid", f"kid {kid!r} absent from JWKS")

    pyjwk = _load_public_pyjwk(jwk, expected_kid=kid, expected_alg=alg)

    try:
        # Delegate signature verification (132-byte RFC 7518 P1363; rejects DER),
        # alg pinning, iss, and aud checks to PyJWT. Validate exp/iat explicitly
        # against the caller-supplied `now` so clock injection stays deterministic
        # and exp-iat <= 900s + strict int checks are enforced.
        claims: dict[str, Any] = jwt.decode(
            credential,
            key=pyjwk,
            algorithms=list(config.allowed_algs),
            issuer=config.expected_issuer,
            audience=config.expected_audience,
            options={
                "verify_signature": True,
                "verify_iss": True,
                "verify_aud": True,
                "verify_exp": False,
                "verify_iat": False,
                "verify_nbf": False,
            },
        )
    except jwt.InvalidAlgorithmError as exc:
        raise VerifyError("alg_pinned", str(exc)) from exc
    except jwt.InvalidIssuerError as exc:
        raise VerifyError("issuer", str(exc)) from exc
    except jwt.InvalidAudienceError as exc:
        raise VerifyError("audience", str(exc)) from exc
    except jwt.PyJWTError as exc:
        raise VerifyError("signature", str(exc)) from exc

    # PyJWT also accepts aud as a list containing expected_audience; OSEP-0025
    # requires an exact single-string canonical aud claim.
    if claims.get("aud") != config.expected_audience:
        raise VerifyError("audience", "aud must match expected_audience exactly")

    iat = claims.get("iat")
    exp = claims.get("exp")
    if type(iat) is not int or type(exp) is not int:
        raise VerifyError("window", "iat/exp must be integer seconds")
    if exp - iat <= 0 or exp - iat > TTL_MAX_SECONDS:
        raise VerifyError("window", f"exp-iat must be in (0, {TTL_MAX_SECONDS}]")
    if now > exp + LEEWAY_SECONDS:
        raise VerifyError("expired", f"now {now} > exp {exp} + {LEEWAY_SECONDS}s")
    if iat > now + LEEWAY_SECONDS:
        raise VerifyError(
            "iat_future", f"iat {iat} is more than {LEEWAY_SECONDS}s in the future"
        )

    jti = claims.get("jti")
    if not isinstance(jti, str) or not jti:
        raise VerifyError("jti_missing", "jti claim must be a non-empty string")

    sub = claims.get("sub")
    if not isinstance(sub, str) or not sub:
        raise VerifyError("subject_mismatch", "sub claim missing")
    if sub != document_subject:
        raise VerifyError(
            "subject_mismatch", "JWT sub does not equal the resolve document subject"
        )

    if isinstance(parsed_kid, ParsedSidecarKid):
        if parsed_kid.sandbox_id != sub:
            raise VerifyError(
                "kid_scope_mismatch",
                f"sidecar kid sandboxId {parsed_kid.sandbox_id!r} != sub {sub!r}",
            )
    elif isinstance(parsed_kid, ParsedPoolKid):
        if config.allowed_pools is not None and parsed_kid.pool not in config.allowed_pools:
            raise VerifyError(
                "pool_not_allowed",
                f"pool {parsed_kid.pool!r} is not in allowed_pools",
            )

    return sub
