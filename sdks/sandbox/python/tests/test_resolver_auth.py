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

import json
from pathlib import Path
from typing import Any

import jwt
import pytest
from cryptography.hazmat.primitives.asymmetric import ec
from jwt.algorithms import ECAlgorithm

from opensandbox.resolver_auth import (
    CREDENTIAL_HEADER,
    DEFAULT_ISSUER,
    DEFAULT_MAX_CACHE_AGE_SECONDS,
    LEEWAY_SECONDS,
    MAX_POOL_NAME_LEN,
    TTL_MAX_SECONDS,
    CredentialVaultCallerAuth,
    VerifierConfig,
    VerifyError,
    canonical_resolver_audience,
    is_valid_kid,
    parse_kid,
    verify_credential,
)

_VECTORS_PATH = (
    Path(__file__).resolve().parents[4]
    / "components"
    / "egress"
    / "pkg"
    / "credentialvault"
    / "testdata"
    / "resolver_auth_vectors.json"
)


def _mint_es512(
    key: ec.EllipticCurvePrivateKey,
    *,
    header: dict[str, Any],
    claims: dict[str, Any],
) -> str:
    extra_headers = {k: v for k, v in header.items() if k != "alg"}
    return jwt.encode(claims, key, algorithm=header["alg"], headers=extra_headers)


def _pub_jwk(key: ec.EllipticCurvePrivateKey, kid: str) -> dict[str, str]:
    jwk = ECAlgorithm.to_jwk(key.public_key(), as_dict=True)
    return {
        "kty": jwk["kty"],
        "crv": jwk["crv"],
        "x": jwk["x"],
        "y": jwk["y"],
        "kid": kid,
        "alg": "ES512",
        "use": "sig",
    }


def test_shared_cross_language_vectors():
    vectors = json.loads(_VECTORS_PATH.read_text(encoding="utf-8"))
    contract = vectors["contract"]
    assert CREDENTIAL_HEADER == contract["header"]
    assert DEFAULT_ISSUER == contract["issuer"]
    assert TTL_MAX_SECONDS == contract["ttl_max_seconds"]
    assert LEEWAY_SECONDS == contract["leeway_seconds"]
    assert MAX_POOL_NAME_LEN == contract["max_pool_name_length"]
    assert DEFAULT_MAX_CACHE_AGE_SECONDS == 900.0

    for case in vectors["audience_cases"]:
        assert canonical_resolver_audience(case["endpoint"]) == case["expected"]

    keys = vectors["keys"]
    for pv in vectors["positive_vectors"]:
        cfg = VerifierConfig(
            jwks_base="https://server.internal/v1/credential-vault",
            expected_issuer=pv["expected_issuer"],
            expected_audience=pv["expected_aud"],
            allowed_pools=frozenset(pv["allowed_pools"]) if pv.get("allowed_pools") else None,
        )
        sub = verify_credential(
            pv["credential"],
            jwk=keys[pv["kid"]],
            document_subject=pv["document_subject"],
            config=cfg,
            now=pv["now"],
        )
        assert sub == pv["document_subject"], pv["name"]

    for nv in vectors["negative_vectors"]:
        cfg = VerifierConfig(
            jwks_base="https://server.internal/v1/credential-vault",
            expected_issuer=nv["expected_issuer"],
            expected_audience=nv["expected_aud"],
            allowed_pools=frozenset(nv["allowed_pools"]) if nv.get("allowed_pools") else None,
        )
        jwk = nv.get("override_jwk") or keys.get(nv.get("kid", ""))
        with pytest.raises(VerifyError) as exc_info:
            verify_credential(
                nv["credential"],
                jwk=jwk,
                document_subject=nv["document_subject"],
                config=cfg,
                now=nv["now"],
            )
        assert exc_info.value.code == nv["expected_error"], nv["name"]


def test_kid_grammar_and_canonical_audience_edge_cases():
    assert is_valid_kid("pool.team.a.v1")
    assert is_valid_kid("sbx.default.sbx-1.a1b2c3d4e5f6")
    assert is_valid_kid(f"pool.{'a' * 253}.v1")
    assert not is_valid_kid(f"pool.{'a' * 254}.v1")
    assert parse_kid("pool-a:v1") is None
    assert parse_kid("pool.team..a.v1") is None
    assert parse_kid("sbx.default.sbx-1.short") is None

    with pytest.raises(ValueError):
        canonical_resolver_audience("http://resolver.internal")
    with pytest.raises(ValueError):
        canonical_resolver_audience("unix:///run/spi.sock")


def test_jwks_client_rfc7517_cache_15m_refresh_404_revocation_and_transient_503():
    key = ec.generate_private_key(ec.SECP521R1())
    kid = "sbx.default.sbx-1.a1b2c3d4e5f6"
    jwk = _pub_jwk(key, kid)
    aud = canonical_resolver_audience("https://resolver.internal:443/")

    now_box = [1790000100.0]
    mode = ["ok"]
    fetches: list[str] = []

    def transport(url: str, *, timeout: float) -> tuple[int, bytes]:
        fetches.append(url)
        if mode[0] == "ok":
            return 200, json.dumps({"keys": [jwk]}).encode("utf-8")
        if mode[0] == "404":
            return 404, b'{"detail":"unknown kid"}'
        return 503, b'{"detail":"unavailable"}'

    auth = CredentialVaultCallerAuth(
        jwks_base="https://server.internal/v1/credential-vault",
        expected_aud=aud,
        transport=transport,
        now=lambda: now_box[0],
    )

    def make_token(now_ts: int) -> str:
        return _mint_es512(
            key,
            header={"alg": "ES512", "typ": "JWT", "kid": kid},
            claims={
                "iss": DEFAULT_ISSUER,
                "aud": aud,
                "sub": "sbx-1",
                "iat": now_ts - 10,
                "exp": now_ts + 890,
                "jti": "nonce123",
            },
        )

    # First call fetches RFC 7517 {"keys": [jwk]}.
    assert auth.verify_caller(make_token(int(now_box[0])), document_subject="sbx-1") == "sbx-1"
    assert auth.jwks_fetch_count == 1
    assert fetches == [f"https://server.internal/v1/credential-vault/jwks/{kid}"]

    # Within 15 minutes: verified completely offline (no fetch even if server is down).
    mode[0] = "503"
    now_box[0] += 899.0
    assert auth.verify_caller(make_token(int(now_box[0])), document_subject="sbx-1") == "sbx-1"
    assert auth.jwks_fetch_count == 1

    # Past 15 minutes (900s): forces refresh; 503 fails closed without negative-caching.
    now_box[0] += 2.0
    with pytest.raises(VerifyError) as exc_info:
        auth.verify_caller(make_token(int(now_box[0])), document_subject="sbx-1")
    assert exc_info.value.code == "unknown_kid"
    assert auth.jwks_fetch_count == 2

    # Server recovers immediately -> retry succeeds (proving 503 wasn't negative-cached).
    mode[0] = "ok"
    assert auth.verify_caller(make_token(int(now_box[0])), document_subject="sbx-1") == "sbx-1"
    assert auth.jwks_fetch_count == 3

    # Past another 15 minutes, server returns 404 -> immediately revokes & negative-caches.
    mode[0] = "404"
    now_box[0] += 901.0
    with pytest.raises(VerifyError) as exc_info:
        auth.verify_caller(make_token(int(now_box[0])), document_subject="sbx-1")
    assert exc_info.value.code == "unknown_kid"
    assert auth.jwks_fetch_count == 4

    # Subsequent call within negative TTL hits negative cache (zero new HTTP fetches).
    with pytest.raises(VerifyError):
        auth.verify_caller(make_token(int(now_box[0])), document_subject="sbx-1")
    assert auth.jwks_fetch_count == 4

    # Malformed kid rejected locally before any HTTP call.
    bad_tok = _mint_es512(
        key,
        header={"alg": "ES512", "typ": "JWT", "kid": "pool-a:v1"},
        claims={
            "iss": DEFAULT_ISSUER,
            "aud": aud,
            "sub": "sbx-1",
            "iat": int(now_box[0]) - 10,
            "exp": int(now_box[0]) + 890,
            "jti": "nonce",
        },
    )
    with pytest.raises(VerifyError) as exc_info:
        auth.verify_caller(bad_tok, document_subject="sbx-1")
    assert exc_info.value.code == "kid_grammar"
    assert auth.jwks_fetch_count == 4


def test_jwks_client_prechecks_before_http_and_requires_jti_and_closes():
    key = ec.generate_private_key(ec.SECP521R1())
    aud = canonical_resolver_audience("https://resolver.internal")
    now_ts = 1790000100
    fetches: list[str] = []

    def transport(url: str, *, timeout: float) -> tuple[int, bytes]:
        fetches.append(url)
        return 200, json.dumps({"keys": [_pub_jwk(key, "pool.pool-a.v1")]}).encode("utf-8")

    with CredentialVaultCallerAuth(
        jwks_base="https://server.internal/v1/credential-vault",
        expected_aud=aud,
        allowed_pools=["pool-a"],
        transport=transport,
        now=lambda: float(now_ts),
    ) as auth:
        base_claims = {
            "iss": DEFAULT_ISSUER,
            "aud": aud,
            "sub": "sbx-1",
            "iat": now_ts - 10,
            "exp": now_ts + 890,
            "jti": "nonce-1",
        }
        # Disallowed alg, bad typ, unexpected header param, disallowed pool, and
        # mismatched sidecar subject MUST all fail locally with zero JWKS fetches.
        bad_cases = [
            (
                jwt.encode(base_claims, "secret", algorithm="HS256", headers={"kid": "pool.pool-a.v1", "typ": "JWT"}),
                "sbx-1",
                "alg_pinned",
            ),
            (
                _mint_es512(key, header={"alg": "ES512", "typ": "at+jwt", "kid": "pool.pool-a.v1"}, claims=base_claims),
                "sbx-1",
                "typ_invalid",
            ),
            (
                _mint_es512(
                    key,
                    header={"alg": "ES512", "typ": "JWT", "kid": "pool.pool-a.v1", "jku": "https://evil.example/jwks"},
                    claims=base_claims,
                ),
                "sbx-1",
                "header_parameter",
            ),
            (
                _mint_es512(key, header={"alg": "ES512", "typ": "JWT", "kid": "pool.pool-b.v1"}, claims=base_claims),
                "sbx-1",
                "pool_not_allowed",
            ),
            (
                _mint_es512(
                    key,
                    header={"alg": "ES512", "typ": "JWT", "kid": "sbx.default.sbx-other.a1b2c3d4"},
                    claims=base_claims,
                ),
                "sbx-1",
                "kid_scope_mismatch",
            ),
        ]
        for token, doc_sub, expected_code in bad_cases:
            with pytest.raises(VerifyError) as exc_info:
                auth.verify_caller(token, document_subject=doc_sub)
            assert exc_info.value.code == expected_code
        assert fetches == []
        assert auth.jwks_fetch_count == 0
        assert auth._client._misses == {}

        # Missing or empty jti is rejected after signature verification.
        no_jti = _mint_es512(
            key,
            header={"alg": "ES512", "typ": "JWT", "kid": "pool.pool-a.v1"},
            claims={k: v for k, v in base_claims.items() if k != "jti"},
        )
        with pytest.raises(VerifyError) as exc_info:
            auth.verify_caller(no_jti, document_subject="sbx-1")
        assert exc_info.value.code == "jti_missing"

    # Context manager also closes owned httpx.Client cleanly.
    with CredentialVaultCallerAuth(
        jwks_base="https://server.internal/v1/credential-vault",
        expected_aud=aud,
    ) as owned_auth:
        assert owned_auth._client._owned_transport is not None
        assert not owned_auth._client._owned_transport._client.is_closed
    assert owned_auth._client._owned_transport._client.is_closed


def test_jwks_client_caps_cross_kid_concurrent_fetches():
    import threading

    key = ec.generate_private_key(ec.SECP521R1())
    aud = canonical_resolver_audience("https://resolver.internal")
    now_ts = 1790000100
    kid_a = "sbx.default.sbx-a.a1b2c3d4"
    kid_b = "sbx.default.sbx-b.a1b2c3d4"

    entered_a = threading.Event()
    release_a = threading.Event()

    def transport(url: str, *, timeout: float) -> tuple[int, bytes]:
        if url.endswith(kid_a):
            entered_a.set()
            release_a.wait(timeout=2.0)
            return 200, json.dumps({"keys": [_pub_jwk(key, kid_a)]}).encode("utf-8")
        return 200, json.dumps({"keys": [_pub_jwk(key, kid_b)]}).encode("utf-8")

    auth = CredentialVaultCallerAuth(
        jwks_base="https://server.internal/v1/credential-vault",
        expected_aud=aud,
        transport=transport,
        now=lambda: float(now_ts),
        fetch_timeout=0.05,
        max_concurrent_fetches=1,
    )

    def make_tok(kid: str, sub: str) -> str:
        return _mint_es512(
            key,
            header={"alg": "ES512", "typ": "JWT", "kid": kid},
            claims={
                "iss": DEFAULT_ISSUER,
                "aud": aud,
                "sub": sub,
                "iat": now_ts - 10,
                "exp": now_ts + 890,
                "jti": f"nonce-{sub}",
            },
        )

    result_a: list[str] = []
    thread_a = threading.Thread(
        target=lambda: result_a.append(
            auth.verify_caller(make_tok(kid_a, "sbx-a"), document_subject="sbx-a")
        )
    )
    thread_a.start()
    assert entered_a.wait(timeout=2.0)

    # Distinct kid_b exceeds max_concurrent_fetches=1 -> fails closed without negative-caching.
    with pytest.raises(VerifyError) as exc_info:
        auth.verify_caller(make_tok(kid_b, "sbx-b"), document_subject="sbx-b")
    assert exc_info.value.code == "unknown_kid"
    assert "concurrency budget" in exc_info.value.detail
    assert auth._client._misses == {}

    release_a.set()
    thread_a.join(timeout=2.0)
    assert result_a == ["sbx-a"]

    # Once slot frees, kid_b succeeds immediately.
    assert auth.verify_caller(make_tok(kid_b, "sbx-b"), document_subject="sbx-b") == "sbx-b"


def test_tls_cannot_be_disabled_and_jwks_base_must_be_https():
    import ssl

    with pytest.raises(ValueError, match="https://"):
        CredentialVaultCallerAuth(
            jwks_base="http://server.internal/v1/credential-vault",
            expected_aud="credential-resolver@https://resolver.internal",
        )
    with pytest.raises(ValueError, match="TLS verification cannot be disabled"):
        CredentialVaultCallerAuth(
            jwks_base="https://server.internal/v1/credential-vault",
            expected_aud="credential-resolver@https://resolver.internal",
            ca_cert=False,  # type: ignore[arg-type]
        )

    no_verify_ctx = ssl.create_default_context()
    no_verify_ctx.check_hostname = False
    no_verify_ctx.verify_mode = ssl.CERT_NONE
    with pytest.raises(ValueError, match="CERT_REQUIRED"):
        CredentialVaultCallerAuth(
            jwks_base="https://server.internal/v1/credential-vault",
            expected_aud="credential-resolver@https://resolver.internal",
            ca_cert=no_verify_ctx,
        )

    no_hostname_ctx = ssl.create_default_context()
    no_hostname_ctx.check_hostname = False
    with pytest.raises(ValueError, match="check_hostname"):
        CredentialVaultCallerAuth(
            jwks_base="https://server.internal/v1/credential-vault",
            expected_aud="credential-resolver@https://resolver.internal",
            ca_cert=no_hostname_ctx,
        )

    valid_ctx = ssl.create_default_context()
    with CredentialVaultCallerAuth(
        jwks_base="https://server.internal/v1/credential-vault",
        expected_aud="credential-resolver@https://resolver.internal",
        ca_cert=valid_ctx,
    ) as auth:
        assert auth.config.jwks_base == "https://server.internal/v1/credential-vault"
