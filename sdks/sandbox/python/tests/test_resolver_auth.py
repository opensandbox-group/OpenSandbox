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


def test_jwks_client_singleflight_preserved_across_waiters_after_transient_error(
    monkeypatch: pytest.MonkeyPatch,
):
    import threading
    import types

    from opensandbox.resolver_auth import jwks as jwks_mod

    key = ec.generate_private_key(ec.SECP521R1())
    kid = "sbx.default.sbx-sf.a1b2c3d4"
    jwk = _pub_jwk(key, kid)
    aud = canonical_resolver_audience("https://resolver.internal")
    now_ts = 1790000100

    first_started = threading.Event()
    first_release = threading.Event()
    second_started = threading.Event()
    second_release = threading.Event()
    duplicate_fetch_seen = threading.Event()
    t3_observed = threading.Event()

    state_lock = threading.Lock()
    real_lock = threading.Lock
    calls = 0
    active_fetches = 0
    max_active_fetches = 0

    class _TrackingLock:
        def __init__(self) -> None:
            self._lock = real_lock()
            self.contended = threading.Event()
            self.holder_count = 0

        def __enter__(self) -> bool:
            with state_lock:
                if self.holder_count > 0:
                    self.contended.set()
                    if watched_flight_lock and self is watched_flight_lock[0]:
                        t3_observed.set()
            self._lock.acquire()
            with state_lock:
                self.holder_count += 1
            return True

        def __exit__(self, exc_type: object, exc: object, tb: object) -> None:
            with state_lock:
                self.holder_count -= 1
            self._lock.release()

        def locked(self) -> bool:
            return self._lock.locked()

    watched_flight_lock: list[_TrackingLock] = []

    def transport(url: str, *, timeout: float) -> tuple[int, bytes]:
        nonlocal calls, active_fetches, max_active_fetches
        with state_lock:
            calls += 1
            call_num = calls
            active_fetches += 1
            max_active_fetches = max(max_active_fetches, active_fetches)
            if active_fetches > 1:
                duplicate_fetch_seen.set()
                t3_observed.set()
        try:
            if call_num == 1:
                first_started.set()
                assert first_release.wait(timeout=5.0)
                return 503, b'{"detail":"unavailable"}'
            if call_num == 2:
                second_started.set()
                assert second_release.wait(timeout=5.0)
                return 200, json.dumps({"keys": [jwk]}).encode("utf-8")
            return 200, json.dumps({"keys": [jwk]}).encode("utf-8")
        finally:
            with state_lock:
                active_fetches -= 1

    auth = CredentialVaultCallerAuth(
        jwks_base="https://server.internal/v1/credential-vault",
        expected_aud=aud,
        transport=transport,
        now=lambda: float(now_ts),
        max_cache_age=900.0,
    )
    monkeypatch.setattr(
        jwks_mod,
        "threading",
        types.SimpleNamespace(
            Lock=_TrackingLock,
            BoundedSemaphore=threading.BoundedSemaphore,
        ),
    )

    tok = _mint_es512(
        key,
        header={"alg": "ES512", "typ": "JWT", "kid": kid},
        claims={
            "iss": DEFAULT_ISSUER,
            "aud": aud,
            "sub": "sbx-sf",
            "iat": now_ts - 10,
            "exp": now_ts + 890,
            "jti": f"nonce-{now_ts}",
        },
    )

    t1_errors: list[VerifyError] = []
    t2_results: list[str] = []
    t3_results: list[str] = []

    def run_t1() -> None:
        try:
            auth.verify_caller(tok, document_subject="sbx-sf")
        except VerifyError as exc:
            t1_errors.append(exc)

    def run_t2() -> None:
        t2_results.append(auth.verify_caller(tok, document_subject="sbx-sf"))

    def run_t3() -> None:
        t3_results.append(auth.verify_caller(tok, document_subject="sbx-sf"))

    t1 = threading.Thread(target=run_t1)
    t2 = threading.Thread(target=run_t2)
    t3 = threading.Thread(target=run_t3)
    try:
        t1.start()
        assert first_started.wait(timeout=5.0)
        with auth._client._lock:
            entry = auth._client._inflight[kid]
        first_flight_lock = getattr(entry, "lock", entry)
        assert isinstance(first_flight_lock, _TrackingLock)

        # Queue t2 behind t1 on the same per-kid flight lock.
        t2.start()
        assert first_flight_lock.contended.wait(timeout=5.0)

        # Release t1 (transient 503); t2 wakes up and starts the replacement fetch.
        first_flight_lock.contended.clear()
        first_release.set()
        t1.join(timeout=5.0)
        assert not t1.is_alive()
        assert len(t1_errors) == 1
        assert t1_errors[0].code == "unknown_kid"
        assert second_started.wait(timeout=5.0)

        # While t2 is still blocked in transport, start t3 and wait deterministically
        # until t3 either queues behind t2 on the same flight lock or triggers a
        # duplicate concurrent fetch.
        watched_flight_lock.append(first_flight_lock)
        t3.start()
        assert t3_observed.wait(timeout=5.0)
        assert not duplicate_fetch_seen.is_set()
        assert first_flight_lock.contended.is_set()
        assert first_flight_lock.locked()
        with auth._client._lock:
            current_entry = auth._client._inflight.get(kid)
            assert current_entry is entry
            if hasattr(current_entry, "waiters"):
                assert len(current_entry.waiters) == 2

        second_release.set()
        t2.join(timeout=5.0)
        t3.join(timeout=5.0)
        assert not t2.is_alive()
        assert not t3.is_alive()
    finally:
        first_release.set()
        second_release.set()
        for thread in (t1, t2, t3):
            if thread.is_alive():
                thread.join(timeout=5.0)

    assert max_active_fetches == 1
    assert auth.jwks_fetch_count == 2
    assert t2_results == ["sbx-sf"]
    assert t3_results == ["sbx-sf"]
    assert auth._client._inflight == {}


def test_jwks_client_stamps_cache_entries_at_fetch_completion():
    key = ec.generate_private_key(ec.SECP521R1())
    kid_ok = "sbx.default.sbx-ok.a1b2c3d4"
    kid_missing = "sbx.default.sbx-miss.a1b2c3d4"
    jwk_ok = _pub_jwk(key, kid_ok)
    aud = canonical_resolver_audience("https://resolver.internal")
    now_box = [1790000100.0]

    def transport(url: str, *, timeout: float) -> tuple[int, bytes]:
        # Simulate slow semaphore wait / network RTT advancing the clock during fetch.
        now_box[0] += 8.0
        if url.endswith(kid_ok):
            return 200, json.dumps({"keys": [jwk_ok]}).encode("utf-8")
        return 404, b'{"detail":"unknown kid"}'

    auth = CredentialVaultCallerAuth(
        jwks_base="https://server.internal/v1/credential-vault",
        expected_aud=aud,
        transport=transport,
        now=lambda: now_box[0],
        max_cache_age=10.0,
        negative_ttl=10.0,
    )

    def make_tok(kid: str, sub: str, ts: int) -> str:
        return _mint_es512(
            key,
            header={"alg": "ES512", "typ": "JWT", "kid": kid},
            claims={
                "iss": DEFAULT_ISSUER,
                "aud": aud,
                "sub": sub,
                "iat": ts - 10,
                "exp": ts + 890,
                "jti": f"nonce-{sub}-{ts}",
            },
        )

    # Positive cache: fetched at t=100, completed at t=108 with max_cache_age=10.
    assert (
        auth.verify_caller(
            make_tok(kid_ok, "sbx-ok", int(now_box[0])), document_subject="sbx-ok"
        )
        == "sbx-ok"
    )
    assert auth.jwks_fetch_count == 1
    assert now_box[0] == 1790000108.0

    # At t=113 (5s after completion, 13s after start): must still be a cache hit.
    now_box[0] += 5.0
    assert (
        auth.verify_caller(
            make_tok(kid_ok, "sbx-ok", int(now_box[0])), document_subject="sbx-ok"
        )
        == "sbx-ok"
    )
    assert auth.jwks_fetch_count == 1

    # Past 10s after completion (t=119): must refresh.
    now_box[0] += 6.0
    assert (
        auth.verify_caller(
            make_tok(kid_ok, "sbx-ok", int(now_box[0])), document_subject="sbx-ok"
        )
        == "sbx-ok"
    )
    assert auth.jwks_fetch_count == 2

    # Negative cache: 404 started at t=127, completed at t=135 with negative_ttl=10.
    with pytest.raises(VerifyError) as exc_info:
        auth.verify_caller(
            make_tok(kid_missing, "sbx-miss", int(now_box[0])),
            document_subject="sbx-miss",
        )
    assert exc_info.value.code == "unknown_kid"
    assert auth.jwks_fetch_count == 3

    # At t=140 (5s after completion, 13s after start): must still hit negative cache.
    now_box[0] += 5.0
    with pytest.raises(VerifyError) as exc_info:
        auth.verify_caller(
            make_tok(kid_missing, "sbx-miss", int(now_box[0])),
            document_subject="sbx-miss",
        )
    assert exc_info.value.code == "unknown_kid"
    assert auth.jwks_fetch_count == 3

    # Past 10s after completion (t=146): negative entry expired and must refresh.
    now_box[0] += 6.0
    with pytest.raises(VerifyError) as exc_info:
        auth.verify_caller(
            make_tok(kid_missing, "sbx-miss", int(now_box[0])),
            document_subject="sbx-miss",
        )
    assert exc_info.value.code == "unknown_kid"
    assert auth.jwks_fetch_count == 4


def test_jwks_client_singleflight_cleans_up_inflight_on_404_and_transport_error(
    monkeypatch: pytest.MonkeyPatch,
):
    import threading
    import types

    from opensandbox.resolver_auth import jwks as jwks_mod

    key = ec.generate_private_key(ec.SECP521R1())
    kid_404 = "sbx.default.sbx-404.a1b2c3d4"
    kid_err = "sbx.default.sbx-err.a1b2c3d4"
    aud = canonical_resolver_audience("https://resolver.internal")
    now_ts = 1790000100

    entered = threading.Event()
    release = threading.Event()
    state_lock = threading.Lock()
    real_lock = threading.Lock

    class _TrackingLock:
        def __init__(self) -> None:
            self._lock = real_lock()
            self.contended = threading.Event()
            self.holder_count = 0

        def __enter__(self) -> bool:
            with state_lock:
                if self.holder_count > 0:
                    self.contended.set()
            self._lock.acquire()
            with state_lock:
                self.holder_count += 1
            return True

        def __exit__(self, exc_type: object, exc: object, tb: object) -> None:
            with state_lock:
                self.holder_count -= 1
            self._lock.release()

    def transport(url: str, *, timeout: float) -> tuple[int, bytes]:
        if url.endswith(kid_404):
            entered.set()
            assert release.wait(timeout=5.0)
            return 404, b'{"detail":"unknown kid"}'
        raise RuntimeError("connection reset")

    auth = CredentialVaultCallerAuth(
        jwks_base="https://server.internal/v1/credential-vault",
        expected_aud=aud,
        transport=transport,
        now=lambda: float(now_ts),
        negative_ttl=300.0,
    )
    monkeypatch.setattr(
        jwks_mod,
        "threading",
        types.SimpleNamespace(
            Lock=_TrackingLock,
            BoundedSemaphore=threading.BoundedSemaphore,
        ),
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
                "jti": f"nonce-{sub}-{now_ts}",
            },
        )

    tok_404 = make_tok(kid_404, "sbx-404")
    errors_404: list[VerifyError] = []

    def call_404() -> None:
        try:
            auth.verify_caller(tok_404, document_subject="sbx-404")
        except VerifyError as exc:
            errors_404.append(exc)

    t1 = threading.Thread(target=call_404)
    t2 = threading.Thread(target=call_404)
    try:
        t1.start()
        assert entered.wait(timeout=5.0)
        with auth._client._lock:
            entry = auth._client._inflight[kid_404]
        flight_lock = getattr(entry, "lock", entry)
        assert isinstance(flight_lock, _TrackingLock)

        t2.start()
        assert flight_lock.contended.wait(timeout=5.0)

        release.set()
        t1.join(timeout=5.0)
        t2.join(timeout=5.0)
        assert not t1.is_alive()
        assert not t2.is_alive()
    finally:
        release.set()
        for thread in (t1, t2):
            if thread.is_alive():
                thread.join(timeout=5.0)

    assert len(errors_404) == 2
    assert all(e.code == "unknown_kid" for e in errors_404)
    assert auth.jwks_fetch_count == 1
    assert auth._client._inflight == {}

    with pytest.raises(VerifyError) as exc_info:
        auth.verify_caller(
            make_tok(kid_err, "sbx-err"), document_subject="sbx-err"
        )
    assert exc_info.value.code == "unknown_kid"
    assert "connection reset" in exc_info.value.detail
    assert auth._client._inflight == {}


def test_jwks_client_reentrant_now_callback_reading_fetch_count_does_not_deadlock():
    import threading

    vectors = json.loads(_VECTORS_PATH.read_text(encoding="utf-8"))
    case_404 = vectors["positive_vectors"][0]
    case_200 = vectors["positive_vectors"][1]
    jwk_200 = vectors["keys"][case_200["kid"]]

    def transport(url: str, *, timeout: float) -> tuple[int, bytes]:
        if url.endswith(case_200["kid"]):
            return 200, json.dumps({"keys": [jwk_200]}).encode("utf-8")
        return 404, b'{"detail":"unknown kid"}'

    auth: CredentialVaultCallerAuth
    auth = CredentialVaultCallerAuth(
        jwks_base="https://server.internal/v1/credential-vault",
        expected_aud=case_404["expected_aud"],
        allowed_pools=case_200.get("allowed_pools"),
        transport=transport,
        now=lambda: float(case_404["now"]) + auth.jwks_fetch_count,
    )

    outcome: dict[str, Any] = {}
    errors: list[BaseException] = []

    def run_sequence() -> None:
        try:
            # 1. Cold-start 404 lookup.
            with pytest.raises(VerifyError) as first_exc:
                auth.verify_caller(
                    case_404["credential"],
                    document_subject=case_404["document_subject"],
                )
            outcome["cold_404_code"] = first_exc.value.code
            outcome["count_after_cold_404"] = auth.jwks_fetch_count

            # 2. Negative-cache hit for the same kid.
            with pytest.raises(VerifyError) as hit_exc:
                auth.verify_caller(
                    case_404["credential"],
                    document_subject=case_404["document_subject"],
                )
            outcome["neg_hit_code"] = hit_exc.value.code
            outcome["count_after_neg_hit"] = auth.jwks_fetch_count

            # 3. Subsequent different kid (200 cold fetch).
            outcome["cold_200_sub"] = auth.verify_caller(
                case_200["credential"],
                document_subject=case_200["document_subject"],
            )
            outcome["count_after_cold_200"] = auth.jwks_fetch_count

            # 4. Positive-cache hit for the second kid.
            outcome["pos_hit_sub"] = auth.verify_caller(
                case_200["credential"],
                document_subject=case_200["document_subject"],
            )
            outcome["count_after_pos_hit"] = auth.jwks_fetch_count
        except BaseException as exc:
            errors.append(exc)

    worker = threading.Thread(target=run_sequence, daemon=True)
    worker.start()
    worker.join(timeout=5.0)
    assert not worker.is_alive(), "reentrant now() reading jwks_fetch_count deadlocked"
    assert not errors, f"unexpected error in worker: {errors[0]!r}"

    assert outcome == {
        "cold_404_code": "unknown_kid",
        "count_after_cold_404": 1,
        "neg_hit_code": "unknown_kid",
        "count_after_neg_hit": 1,
        "cold_200_sub": case_200["document_subject"],
        "count_after_cold_200": 2,
        "pos_hit_sub": case_200["document_subject"],
        "count_after_pos_hit": 2,
    }
    assert auth._client._inflight == {}


def test_jwks_client_flight_cleanup_under_interrupts_and_base_exception(
    monkeypatch: pytest.MonkeyPatch,
):
    import threading
    import types

    from opensandbox.resolver_auth import jwks as jwks_mod

    key = ec.generate_private_key(ec.SECP521R1())
    aud = canonical_resolver_audience("https://resolver.internal")
    now_ts = 1790000100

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

    # 1. BaseException raised by now() during the post-lock cache recheck cleans up _inflight.
    kid_now = "sbx.default.sbx-now.a1b2c3d4"
    jwk_now = _pub_jwk(key, kid_now)
    now_clock_box = [float(now_ts)]
    armed_clock = [False]
    armed_calls = [0]

    def flaky_clock() -> float:
        if armed_clock[0]:
            armed_calls[0] += 1
            if armed_calls[0] == 2:
                raise KeyboardInterrupt("interrupted during post-lock clock check")
        return now_clock_box[0]

    auth_now = CredentialVaultCallerAuth(
        jwks_base="https://server.internal/v1/credential-vault",
        expected_aud=aud,
        transport=lambda url, *, timeout: (
            200,
            json.dumps({"keys": [jwk_now]}).encode("utf-8"),
        ),
        now=flaky_clock,
        max_cache_age=10.0,
    )
    assert (
        auth_now.verify_caller(make_tok(kid_now, "sbx-now"), document_subject="sbx-now")
        == "sbx-now"
    )
    now_clock_box[0] = float(now_ts + 20)
    armed_clock[0] = True
    with pytest.raises(KeyboardInterrupt, match="post-lock clock check"):
        auth_now.verify_caller(make_tok(kid_now, "sbx-now"), document_subject="sbx-now")
    assert auth_now._client._inflight == {}

    # 1b. KeyboardInterrupt while acquiring self._lock for flight registration leaves _inflight empty.
    kid_reg = "sbx.default.sbx-reg.a1b2c3d4"
    real_lock = threading.Lock

    class _InterruptOnRegistrationLock:
        def __init__(self) -> None:
            self._lock = real_lock()
            self.enters = 0

        def __enter__(self) -> bool:
            self.enters += 1
            if self.enters == 2:
                raise KeyboardInterrupt("interrupted during flight registration")
            self._lock.acquire()
            return True

        def __exit__(self, exc_type: object, exc: object, tb: object) -> None:
            self._lock.release()

    auth_reg = CredentialVaultCallerAuth(
        jwks_base="https://server.internal/v1/credential-vault",
        expected_aud=aud,
        transport=lambda url, *, timeout: (404, b'{"detail":"unknown kid"}'),
        now=lambda: float(now_ts),
    )
    auth_reg._client._lock = _InterruptOnRegistrationLock()  # type: ignore[assignment]
    with pytest.raises(KeyboardInterrupt, match="flight registration"):
        auth_reg.verify_caller(make_tok(kid_reg, "sbx-reg"), document_subject="sbx-reg")
    assert auth_reg._client._inflight == {}

    # 2. Interrupting a queued waiter on flight.lock removes only that waiter and leaves leader intact.
    kid_waiter = "sbx.default.sbx-wait.a1b2c3d4"
    jwk_waiter = _pub_jwk(key, kid_waiter)
    leader_entered = threading.Event()
    leader_release = threading.Event()

    class _InterruptSecondEnterLock:
        def __init__(self) -> None:
            self._lock = real_lock()
            self._enters = 0

        def __enter__(self) -> bool:
            self._enters += 1
            if self._enters == 2:
                raise KeyboardInterrupt("waiter interrupted before acquiring flight lock")
            self._lock.acquire()
            return True

        def __exit__(self, exc_type: object, exc: object, tb: object) -> None:
            self._lock.release()

    def waiter_transport(url: str, *, timeout: float) -> tuple[int, bytes]:
        leader_entered.set()
        assert leader_release.wait(timeout=5.0)
        return 200, json.dumps({"keys": [jwk_waiter]}).encode("utf-8")

    auth_waiter = CredentialVaultCallerAuth(
        jwks_base="https://server.internal/v1/credential-vault",
        expected_aud=aud,
        transport=waiter_transport,
        now=lambda: float(now_ts),
    )
    monkeypatch.setattr(
        jwks_mod,
        "threading",
        types.SimpleNamespace(
            Lock=_InterruptSecondEnterLock,
            BoundedSemaphore=threading.BoundedSemaphore,
        ),
    )

    tok_waiter = make_tok(kid_waiter, "sbx-wait")
    leader_results: list[str] = []
    leader = threading.Thread(
        target=lambda: leader_results.append(
            auth_waiter.verify_caller(tok_waiter, document_subject="sbx-wait")
        )
    )
    try:
        leader.start()
        assert leader_entered.wait(timeout=5.0)

        with pytest.raises(KeyboardInterrupt, match="waiter interrupted"):
            auth_waiter.verify_caller(tok_waiter, document_subject="sbx-wait")

        with auth_waiter._client._lock:
            remaining = auth_waiter._client._inflight.get(kid_waiter)
            assert remaining is not None
            if hasattr(remaining, "waiters"):
                assert len(remaining.waiters) == 1

        leader_release.set()
        leader.join(timeout=5.0)
        assert not leader.is_alive()
    finally:
        leader_release.set()
        if leader.is_alive():
            leader.join(timeout=5.0)

    monkeypatch.setattr(jwks_mod, "threading", threading)
    assert leader_results == ["sbx-wait"]
    assert auth_waiter._client._inflight == {}

    # 3. KeyboardInterrupt inside transport releases the semaphore slot and cleans up _inflight.
    kid_trans = "sbx.default.sbx-trans.a1b2c3d4"
    jwk_trans = _pub_jwk(key, kid_trans)
    fail_transport = [True]

    def interrupt_transport(url: str, *, timeout: float) -> tuple[int, bytes]:
        if fail_transport[0]:
            fail_transport[0] = False
            raise KeyboardInterrupt("interrupted during transport")
        return 200, json.dumps({"keys": [jwk_trans]}).encode("utf-8")

    auth_trans = CredentialVaultCallerAuth(
        jwks_base="https://server.internal/v1/credential-vault",
        expected_aud=aud,
        transport=interrupt_transport,
        now=lambda: float(now_ts),
        max_concurrent_fetches=1,
    )
    with pytest.raises(KeyboardInterrupt, match="during transport"):
        auth_trans.verify_caller(make_tok(kid_trans, "sbx-trans"), document_subject="sbx-trans")
    assert auth_trans._client._inflight == {}
    assert (
        auth_trans.verify_caller(make_tok(kid_trans, "sbx-trans"), document_subject="sbx-trans")
        == "sbx-trans"
    )
    assert auth_trans._client._inflight == {}

    # 4. Single KeyboardInterrupt while acquiring self._lock during finally cleanup still
    #    reclaims _inflight[kid] and propagates the interrupt.
    kid_cleanup = "sbx.default.sbx-clean.a1b2c3d4"

    class _InterruptOnCleanupLock:
        def __init__(self, remaining: int) -> None:
            self._lock = real_lock()
            self.remaining = remaining

        def __enter__(self) -> bool:
            if kid_cleanup in auth_cleanup._client._misses and self.remaining > 0:
                self.remaining -= 1
                raise KeyboardInterrupt("interrupted waiting for cleanup lock")
            self._lock.acquire()
            return True

        def __exit__(self, exc_type: object, exc: object, tb: object) -> None:
            self._lock.release()

    auth_cleanup = CredentialVaultCallerAuth(
        jwks_base="https://server.internal/v1/credential-vault",
        expected_aud=aud,
        transport=lambda url, *, timeout: (404, b'{"detail":"unknown kid"}'),
        now=lambda: float(now_ts),
    )
    cleanup_lock = _InterruptOnCleanupLock(remaining=1)
    auth_cleanup._client._lock = cleanup_lock  # type: ignore[assignment]

    with pytest.raises(KeyboardInterrupt, match="cleanup lock"):
        auth_cleanup.verify_caller(
            make_tok(kid_cleanup, "sbx-clean"), document_subject="sbx-clean"
        )
    assert cleanup_lock.remaining == 0
    assert auth_cleanup._client._inflight == {}
    with pytest.raises(VerifyError) as cached_404:
        auth_cleanup.verify_caller(
            make_tok(kid_cleanup, "sbx-clean"), document_subject="sbx-clean"
        )
    assert cached_404.value.code == "unknown_kid"
    assert auth_cleanup.jwks_fetch_count == 1

    # 5. Repeated KeyboardInterrupt during cleanup propagates immediately without spinning,
    #    and dead weak waiter tokens are reclaimed automatically on subsequent lookups/refreshes.
    double_now_box = [float(now_ts)]
    auth_double = CredentialVaultCallerAuth(
        jwks_base="https://server.internal/v1/credential-vault",
        expected_aud=aud,
        transport=lambda url, *, timeout: (404, b'{"detail":"unknown kid"}'),
        now=lambda: double_now_box[0],
        negative_ttl=10.0,
    )

    class _DoubleInterruptCleanupLock:
        def __init__(self, target_kid: str) -> None:
            self._lock = real_lock()
            self.target_kid = target_kid
            self.remaining = 2

        def __enter__(self) -> bool:
            if self.target_kid in auth_double._client._misses and self.remaining > 0:
                self.remaining -= 1
                raise KeyboardInterrupt("repeated cleanup interrupt")
            self._lock.acquire()
            return True

        def __exit__(self, exc_type: object, exc: object, tb: object) -> None:
            self._lock.release()

    double_lock = _DoubleInterruptCleanupLock(kid_cleanup)
    auth_double._client._lock = double_lock  # type: ignore[assignment]
    with pytest.raises(KeyboardInterrupt, match="repeated cleanup interrupt") as double_exc:
        auth_double.verify_caller(
            make_tok(kid_cleanup, "sbx-clean"), document_subject="sbx-clean"
        )
    assert double_exc.value is not None
    assert double_lock.remaining == 0

    # A subsequent cache-hit lookup reclaims the dead token immediately.
    with pytest.raises(VerifyError) as reclaimed_hit:
        auth_double.verify_caller(
            make_tok(kid_cleanup, "sbx-clean"), document_subject="sbx-clean"
        )
    assert reclaimed_hit.value.code == "unknown_kid"
    assert auth_double.jwks_fetch_count == 1
    assert auth_double._client._inflight == {}

    # Repeating the double interrupt followed by an expired-TTL refresh also reclaims _inflight.
    kid_cleanup_refresh = "sbx.default.sbx-clean2.a1b2c3d4"
    double_lock.target_kid = kid_cleanup_refresh
    double_lock.remaining = 2
    with pytest.raises(KeyboardInterrupt, match="repeated cleanup interrupt"):
        auth_double.verify_caller(
            make_tok(kid_cleanup_refresh, "sbx-clean2"), document_subject="sbx-clean2"
        )
    assert double_lock.remaining == 0

    double_now_box[0] += 15.0
    with pytest.raises(VerifyError) as reclaimed_refresh:
        auth_double.verify_caller(
            make_tok(kid_cleanup_refresh, "sbx-clean2"), document_subject="sbx-clean2"
        )
    assert reclaimed_refresh.value.code == "unknown_kid"
    assert auth_double.jwks_fetch_count == 3
    assert auth_double._client._inflight == {}

    # 6. Repeated cleanup interrupt while another waiter is still active on the same flight
    #    preserves the active flight and reclaims the dead token when the active waiter exits.
    kid_shared = "sbx.default.sbx-shared.a1b2c3d4"
    jwk_shared = _pub_jwk(key, kid_shared)
    shared_entered = threading.Event()
    shared_release = threading.Event()

    def shared_transport(url: str, *, timeout: float) -> tuple[int, bytes]:
        shared_entered.set()
        assert shared_release.wait(timeout=5.0)
        return 200, json.dumps({"keys": [jwk_shared]}).encode("utf-8")

    auth_shared = CredentialVaultCallerAuth(
        jwks_base="https://server.internal/v1/credential-vault",
        expected_aud=aud,
        transport=shared_transport,
        now=lambda: float(now_ts),
    )

    class _SharedDoubleInterruptLock:
        def __init__(self) -> None:
            self._lock = real_lock()
            self.armed = False
            self.armed_enters = 0
            self.interrupts_left = 2

        def __enter__(self) -> bool:
            if self.armed:
                self.armed_enters += 1
                # Waiter's first two acquires are fast-path lookup and flight registration;
                # interrupt the subsequent two cleanup-lock attempts in _release_flight.
                if self.armed_enters >= 3 and self.interrupts_left > 0:
                    self.interrupts_left -= 1
                    raise KeyboardInterrupt("shared cleanup interrupt")
            self._lock.acquire()
            return True

        def __exit__(self, exc_type: object, exc: object, tb: object) -> None:
            self._lock.release()

    shared_global_lock = _SharedDoubleInterruptLock()
    auth_shared._client._lock = shared_global_lock  # type: ignore[assignment]
    monkeypatch.setattr(
        jwks_mod,
        "threading",
        types.SimpleNamespace(
            Lock=_InterruptSecondEnterLock,
            BoundedSemaphore=threading.BoundedSemaphore,
        ),
    )

    tok_shared = make_tok(kid_shared, "sbx-shared")
    shared_leader_results: list[str] = []
    shared_leader = threading.Thread(
        target=lambda: shared_leader_results.append(
            auth_shared.verify_caller(tok_shared, document_subject="sbx-shared")
        )
    )
    try:
        shared_leader.start()
        assert shared_entered.wait(timeout=5.0)
        with shared_global_lock._lock:
            shared_entry = auth_shared._client._inflight[kid_shared]

        shared_global_lock.armed = True
        with pytest.raises(KeyboardInterrupt, match="shared cleanup interrupt"):
            auth_shared.verify_caller(tok_shared, document_subject="sbx-shared")
        assert shared_global_lock.interrupts_left == 0

        with shared_global_lock._lock:
            active_entry = auth_shared._client._inflight.get(kid_shared)
            assert active_entry is shared_entry
            if hasattr(active_entry, "waiters"):
                live_waiters = [
                    ref
                    for ref in active_entry.waiters
                    if not callable(ref)
                    or (
                        (tok := ref()) is not None
                        and not getattr(tok, "exited", False)
                    )
                ]
                assert len(live_waiters) == 1

        shared_release.set()
        shared_leader.join(timeout=5.0)
        assert not shared_leader.is_alive()
    finally:
        shared_release.set()
        monkeypatch.setattr(jwks_mod, "threading", threading)
        if shared_leader.is_alive():
            shared_leader.join(timeout=5.0)

    assert shared_leader_results == ["sbx-shared"]
    assert auth_shared.jwks_fetch_count == 1
    assert auth_shared._client._inflight == {}


def test_jwks_client_lock_wait_crossing_ttl_refreshes_positive_and_negative_cache():
    import threading

    vectors = json.loads(_VECTORS_PATH.read_text(encoding="utf-8"))
    case = vectors["positive_vectors"][0]
    jwk = vectors["keys"][case["kid"]]
    base_ts = float(case["now"])
    real_lock = threading.Lock

    class _NotifyContendedLock:
        def __init__(self) -> None:
            self._lock = real_lock()
            self.waiting = threading.Event()
            self.watch_contention = False
            self.owner: int | None = None

        def __enter__(self) -> bool:
            if self.watch_contention and self._lock.locked():
                self.waiting.set()
            self._lock.acquire()
            self.owner = threading.get_ident()
            return True

        def __exit__(self, exc_type: object, exc: object, tb: object) -> None:
            self.owner = None
            self._lock.release()

    def run_direction(initial_status: int, refreshed_status: int) -> None:
        now_box = [base_ts]
        next_status = [initial_status]
        clock_saw_locked: list[bool] = []
        observed_lock = _NotifyContendedLock()

        def clock() -> float:
            clock_saw_locked.append(observed_lock.owner == threading.get_ident())
            return now_box[0]

        def transport(url: str, *, timeout: float) -> tuple[int, bytes]:
            if next_status[0] == 200:
                return 200, json.dumps({"keys": [jwk]}).encode("utf-8")
            return 404, b'{"detail":"unknown kid"}'

        auth = CredentialVaultCallerAuth(
            jwks_base="https://server.internal/v1/credential-vault",
            expected_aud=case["expected_aud"],
            transport=transport,
            now=clock,
            max_cache_age=10.0,
            negative_ttl=10.0,
        )
        auth._client._lock = observed_lock  # type: ignore[assignment]

        # Populate cache at t = base_ts.
        if initial_status == 200:
            assert (
                auth.verify_caller(
                    case["credential"], document_subject=case["document_subject"]
                )
                == case["document_subject"]
            )
        else:
            with pytest.raises(VerifyError) as init_exc:
                auth.verify_caller(
                    case["credential"], document_subject=case["document_subject"]
                )
            assert init_exc.value.code == "unknown_kid"
        assert auth.jwks_fetch_count == 1

        # Hold the global lock while the caller arrives at t = base_ts + 9 (before TTL),
        # then advance the clock past TTL (t = base_ts + 11) before releasing the lock.
        now_box[0] = base_ts + 9.0
        next_status[0] = refreshed_status
        results: list[str] = []
        errors: list[BaseException] = []

        def query() -> None:
            try:
                results.append(
                    auth.verify_caller(
                        case["credential"], document_subject=case["document_subject"]
                    )
                )
            except BaseException as exc:
                errors.append(exc)

        query_thread = threading.Thread(target=query)
        with observed_lock:
            observed_lock.watch_contention = True
            query_thread.start()
            assert observed_lock.waiting.wait(timeout=5.0)
            now_box[0] = base_ts + 11.0
            observed_lock.watch_contention = False

        query_thread.join(timeout=5.0)
        assert not query_thread.is_alive()

        if refreshed_status == 404:
            assert results == []
            assert len(errors) == 1
            assert isinstance(errors[0], VerifyError)
            assert errors[0].code == "unknown_kid"
        else:
            assert errors == []
            assert results == [case["document_subject"]]

        assert auth.jwks_fetch_count == 2
        assert auth._client._inflight == {}
        assert not any(clock_saw_locked), "now() callback must never run while holding self._lock"

    # Positive cache -> 404 revocation across lock wait.
    run_direction(200, 404)
    # Negative cache -> 200 recovery across lock wait.
    run_direction(404, 200)


def test_jwks_client_double_interrupt_with_captured_frame_locals_reclaims_inflight(
    monkeypatch: pytest.MonkeyPatch,
):
    import sys
    import threading
    import traceback
    import types

    from opensandbox.resolver_auth import jwks as jwks_mod

    key = ec.generate_private_key(ec.SECP521R1())
    aud = canonical_resolver_audience("https://resolver.internal")
    now_ts = 1790000100
    real_lock = threading.Lock
    retained_exceptions: list[BaseException] = []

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

    # A. 200 and 404 responses: capture caller frame locals (mirroring CPython 3.11
    #    frame.f_locals caching), trigger repeated cleanup interrupts, keep exception
    #    tracebacks alive, and verify both cache-hit lookup and expired-TTL refresh
    #    reclaim _inflight completely.
    for status_code in (200, 404):
        for follow_up in ("hit", "refresh"):
            kid = f"sbx.default.sbx-fl-{status_code}-{follow_up}.a1b2c3d4"
            sub = f"sbx-fl-{status_code}-{follow_up}"
            jwk = _pub_jwk(key, kid)
            clock_box = [float(now_ts)]

            def observed_transport(
                url: str,
                *,
                timeout: float,
                _status: int = status_code,
                _jwk: dict[str, str] = jwk,
            ) -> tuple[int, bytes]:
                traceback.StackSummary.extract(
                    traceback.walk_stack(sys._getframe()),
                    limit=2,
                    capture_locals=True,
                )
                if _status == 200:
                    return 200, json.dumps({"keys": [_jwk]}).encode("utf-8")
                return 404, b'{"detail":"unknown kid"}'

            auth = CredentialVaultCallerAuth(
                jwks_base="https://server.internal/v1/credential-vault",
                expected_aud=aud,
                transport=observed_transport,
                now=lambda _box=clock_box: _box[0],
                max_cache_age=10.0,
                negative_ttl=10.0,
            )

            class _DoubleInterruptAfterFetchLock:
                def __init__(self, client: Any, target_kid: str) -> None:
                    self._lock = real_lock()
                    self._client = client
                    self._target_kid = target_kid
                    self.remaining = 2

                def __enter__(self) -> bool:
                    populated = (
                        self._target_kid in self._client._keys
                        or self._target_kid in self._client._misses
                    )
                    if populated and self.remaining > 0:
                        self.remaining -= 1
                        raise KeyboardInterrupt("double cleanup interrupt with f_locals")
                    self._lock.acquire()
                    return True

                def __exit__(self, exc_type: object, exc: object, tb: object) -> None:
                    self._lock.release()

            lock = _DoubleInterruptAfterFetchLock(auth._client, kid)
            auth._client._lock = lock  # type: ignore[assignment]
            tok = make_tok(kid, sub)

            with pytest.raises(
                KeyboardInterrupt, match="double cleanup interrupt with f_locals"
            ) as exc_info:
                auth.verify_caller(tok, document_subject=sub)
            retained_exceptions.append(exc_info.value)
            assert lock.remaining == 0

            if follow_up == "refresh":
                clock_box[0] += 15.0

            if status_code == 200:
                assert auth.verify_caller(tok, document_subject=sub) == sub
            else:
                with pytest.raises(VerifyError) as verify_exc:
                    auth.verify_caller(tok, document_subject=sub)
                assert verify_exc.value.code == "unknown_kid"

            expected_fetches = 1 if follow_up == "hit" else 2
            assert auth.jwks_fetch_count == expected_fetches
            assert auth._client._inflight == {}

    # B1. Active waiter coexisting on the same flight while two queued waiters both
    #     capture frame locals and suffer repeated cleanup interrupts before any
    #     subsequent lookup: the active flight stays intact and drains to {} when
    #     the active waiter exits alone (with no follow-up query).
    kid_coexist = "sbx.default.sbx-fl-coexist.a1b2c3d4"
    jwk_coexist = _pub_jwk(key, kid_coexist)
    leader_entered = threading.Event()
    leader_release = threading.Event()
    waiter_barrier = threading.Barrier(2)

    def coexist_transport(url: str, *, timeout: float) -> tuple[int, bytes]:
        leader_entered.set()
        assert leader_release.wait(timeout=5.0)
        return 200, json.dumps({"keys": [jwk_coexist]}).encode("utf-8")

    class _CoexistFlightLock:
        def __init__(self) -> None:
            self._lock = real_lock()
            self._guard = real_lock()
            self._enters = 0

        def __enter__(self) -> bool:
            with self._guard:
                self._enters += 1
                entry_num = self._enters
            if entry_num in (2, 3):
                # Synchronize both waiters after registration so neither drains the
                # other's abandoned record before the active leader exits.
                waiter_barrier.wait(timeout=5.0)
                traceback.StackSummary.extract(
                    traceback.walk_stack(sys._getframe()),
                    limit=2,
                    capture_locals=True,
                )
                raise KeyboardInterrupt("waiter interrupted with captured locals")
            self._lock.acquire()
            return True

        def __exit__(self, exc_type: object, exc: object, tb: object) -> None:
            self._lock.release()

    class _WaiterDoubleInterruptGlobalLock:
        def __init__(self) -> None:
            self._lock = real_lock()
            self._guard = real_lock()
            self.waiter_enters: dict[int, int] = {}
            self.waiter_interrupts_left: dict[int, int] = {}

        def register_waiter(self, tid: int) -> None:
            with self._guard:
                self.waiter_enters[tid] = 0
                self.waiter_interrupts_left[tid] = 2

        def __enter__(self) -> bool:
            tid = threading.get_ident()
            should_interrupt = False
            with self._guard:
                if tid in self.waiter_enters:
                    self.waiter_enters[tid] += 1
                    if (
                        self.waiter_enters[tid] >= 3
                        and self.waiter_interrupts_left[tid] > 0
                    ):
                        self.waiter_interrupts_left[tid] -= 1
                        should_interrupt = True
            if should_interrupt:
                raise KeyboardInterrupt("coexist double cleanup interrupt")
            self._lock.acquire()
            return True

        def __exit__(self, exc_type: object, exc: object, tb: object) -> None:
            self._lock.release()

    auth_coexist = CredentialVaultCallerAuth(
        jwks_base="https://server.internal/v1/credential-vault",
        expected_aud=aud,
        transport=coexist_transport,
        now=lambda: float(now_ts),
    )
    coexist_global_lock = _WaiterDoubleInterruptGlobalLock()
    auth_coexist._client._lock = coexist_global_lock  # type: ignore[assignment]
    monkeypatch.setattr(
        jwks_mod,
        "threading",
        types.SimpleNamespace(
            Lock=_CoexistFlightLock,
            BoundedSemaphore=threading.BoundedSemaphore,
        ),
    )

    tok_coexist = make_tok(kid_coexist, "sbx-fl-coexist")
    leader_results: list[str] = []
    waiter_exceptions: list[BaseException] = []
    waiter_exc_lock = real_lock()

    def run_interrupted_waiter() -> None:
        coexist_global_lock.register_waiter(threading.get_ident())
        try:
            auth_coexist.verify_caller(
                tok_coexist, document_subject="sbx-fl-coexist"
            )
        except KeyboardInterrupt as exc:
            with waiter_exc_lock:
                waiter_exceptions.append(exc)

    leader_thread = threading.Thread(
        target=lambda: leader_results.append(
            auth_coexist.verify_caller(tok_coexist, document_subject="sbx-fl-coexist")
        )
    )
    w1 = threading.Thread(target=run_interrupted_waiter)
    w2 = threading.Thread(target=run_interrupted_waiter)
    try:
        leader_thread.start()
        assert leader_entered.wait(timeout=5.0)
        with coexist_global_lock._lock:
            coexist_entry = auth_coexist._client._inflight[kid_coexist]

        w1.start()
        w2.start()
        w1.join(timeout=5.0)
        w2.join(timeout=5.0)
        assert not w1.is_alive()
        assert not w2.is_alive()
        assert len(waiter_exceptions) == 2
        retained_exceptions.extend(waiter_exceptions)
        assert all(v == 0 for v in coexist_global_lock.waiter_interrupts_left.values())

        with coexist_global_lock._lock:
            active_entry = auth_coexist._client._inflight.get(kid_coexist)
            assert active_entry is coexist_entry
            if hasattr(active_entry, "waiters"):
                live_waiters = [
                    ref
                    for ref in active_entry.waiters
                    if not callable(ref)
                    or (
                        (tok := ref()) is not None
                        and not getattr(tok, "exited", False)
                    )
                ]
                assert len(live_waiters) == 1

        leader_release.set()
        leader_thread.join(timeout=5.0)
        assert not leader_thread.is_alive()
    finally:
        leader_release.set()
        waiter_barrier.abort()
        monkeypatch.setattr(jwks_mod, "threading", threading)
        for thread in (leader_thread, w1, w2):
            if thread.is_alive():
                thread.join(timeout=5.0)

    assert leader_results == ["sbx-fl-coexist"]
    assert auth_coexist.jwks_fetch_count == 1
    assert auth_coexist._client._inflight == {}

    # B2. Active waiter + interrupted waiter with captured frame locals + third caller
    #     joining the preserved flight before both active callers exit.
    kid_third = "sbx.default.sbx-fl-third.a1b2c3d4"
    jwk_third = _pub_jwk(key, kid_third)
    third_leader_entered = threading.Event()
    third_leader_release = threading.Event()
    third_contended = threading.Event()

    def third_transport(url: str, *, timeout: float) -> tuple[int, bytes]:
        third_leader_entered.set()
        assert third_leader_release.wait(timeout=5.0)
        return 200, json.dumps({"keys": [jwk_third]}).encode("utf-8")

    class _ThirdFlightLock:
        def __init__(self) -> None:
            self._lock = real_lock()
            self._enters = 0

        def __enter__(self) -> bool:
            self._enters += 1
            if self._enters == 2:
                traceback.StackSummary.extract(
                    traceback.walk_stack(sys._getframe()),
                    limit=2,
                    capture_locals=True,
                )
                raise KeyboardInterrupt("waiter interrupted before third caller")
            if self._enters == 3:
                third_contended.set()
            self._lock.acquire()
            return True

        def __exit__(self, exc_type: object, exc: object, tb: object) -> None:
            self._lock.release()

    auth_third = CredentialVaultCallerAuth(
        jwks_base="https://server.internal/v1/credential-vault",
        expected_aud=aud,
        transport=third_transport,
        now=lambda: float(now_ts),
    )
    third_global_lock = _WaiterDoubleInterruptGlobalLock()
    auth_third._client._lock = third_global_lock  # type: ignore[assignment]
    monkeypatch.setattr(
        jwks_mod,
        "threading",
        types.SimpleNamespace(
            Lock=_ThirdFlightLock,
            BoundedSemaphore=threading.BoundedSemaphore,
        ),
    )

    tok_third = make_tok(kid_third, "sbx-fl-third")
    third_leader_results: list[str] = []
    third_caller_results: list[str] = []
    t_leader = threading.Thread(
        target=lambda: third_leader_results.append(
            auth_third.verify_caller(tok_third, document_subject="sbx-fl-third")
        )
    )
    t_third = threading.Thread(
        target=lambda: third_caller_results.append(
            auth_third.verify_caller(tok_third, document_subject="sbx-fl-third")
        )
    )
    try:
        t_leader.start()
        assert third_leader_entered.wait(timeout=5.0)
        with third_global_lock._lock:
            third_entry = auth_third._client._inflight[kid_third]

        third_global_lock.register_waiter(threading.get_ident())
        with pytest.raises(
            KeyboardInterrupt, match="coexist double cleanup interrupt"
        ) as exc_info:
            auth_third.verify_caller(tok_third, document_subject="sbx-fl-third")
        retained_exceptions.append(exc_info.value)
        assert third_global_lock.waiter_interrupts_left[threading.get_ident()] == 0

        t_third.start()
        assert third_contended.wait(timeout=5.0)
        with third_global_lock._lock:
            assert auth_third._client._inflight.get(kid_third) is third_entry
            if hasattr(third_entry, "waiters"):
                assert len(third_entry.waiters) == 2

        third_leader_release.set()
        t_leader.join(timeout=5.0)
        t_third.join(timeout=5.0)
        assert not t_leader.is_alive()
        assert not t_third.is_alive()
    finally:
        third_leader_release.set()
        monkeypatch.setattr(jwks_mod, "threading", threading)
        for thread in (t_leader, t_third):
            if thread.is_alive():
                thread.join(timeout=5.0)

    assert third_leader_results == ["sbx-fl-third"]
    assert third_caller_results == ["sbx-fl-third"]
    assert auth_third.jwks_fetch_count == 1
    assert auth_third._client._inflight == {}

    # C. 32 distinct kids each suffer a double cleanup interrupt with captured frame
    #    locals and retained tracebacks, followed by an expired-TTL refresh of each kid.
    many_clock = [float(now_ts)]

    def many_transport(url: str, *, timeout: float) -> tuple[int, bytes]:
        traceback.StackSummary.extract(
            traceback.walk_stack(sys._getframe()),
            limit=2,
            capture_locals=True,
        )
        return 404, b'{"detail":"unknown kid"}'

    auth_many = CredentialVaultCallerAuth(
        jwks_base="https://server.internal/v1/credential-vault",
        expected_aud=aud,
        transport=many_transport,
        now=lambda: many_clock[0],
        negative_ttl=10.0,
    )

    class _ManyKidsDoubleInterruptLock:
        def __init__(self) -> None:
            self._lock = real_lock()
            self.target_kid: str | None = None
            self.remaining = 0

        def __enter__(self) -> bool:
            if (
                self.target_kid is not None
                and self.target_kid in auth_many._client._misses
                and self.remaining > 0
            ):
                self.remaining -= 1
                raise KeyboardInterrupt("many kids double interrupt")
            self._lock.acquire()
            return True

        def __exit__(self, exc_type: object, exc: object, tb: object) -> None:
            self._lock.release()

    many_lock = _ManyKidsDoubleInterruptLock()
    auth_many._client._lock = many_lock  # type: ignore[assignment]

    many_kids = [f"sbx.default.sbx-m{idx:02d}.a1b2c3d4" for idx in range(32)]
    for idx, kid in enumerate(many_kids):
        many_lock.target_kid = kid
        many_lock.remaining = 2
        with pytest.raises(
            KeyboardInterrupt, match="many kids double interrupt"
        ) as exc_info:
            auth_many.verify_caller(
                make_tok(kid, f"sbx-m{idx:02d}"), document_subject=f"sbx-m{idx:02d}"
            )
        retained_exceptions.append(exc_info.value)
        assert many_lock.remaining == 0

    many_lock.target_kid = None
    many_clock[0] += 15.0
    for idx, kid in enumerate(many_kids):
        with pytest.raises(VerifyError) as exc_verify:
            auth_many.verify_caller(
                make_tok(kid, f"sbx-m{idx:02d}"), document_subject=f"sbx-m{idx:02d}"
            )
        assert exc_verify.value.code == "unknown_kid"

    assert len(retained_exceptions) == 39
    assert auth_many.jwks_fetch_count == 64
    assert auth_many._client._inflight == {}


def test_jwks_client_flight_lock_recheck_crossing_ttl_refreshes_positive_and_negative_cache(
    monkeypatch: pytest.MonkeyPatch,
):
    import threading
    import types

    from opensandbox.resolver_auth import jwks as jwks_mod

    vectors = json.loads(_VECTORS_PATH.read_text(encoding="utf-8"))
    case = vectors["positive_vectors"][0]
    jwk = vectors["keys"][case["kid"]]
    base_ts = float(case["now"])
    real_lock = threading.Lock

    class _NotifyContendedLock:
        def __init__(self) -> None:
            self._lock = real_lock()
            self.waiting = threading.Event()
            self.watch_contention = False
            self.owner: int | None = None

        def __enter__(self) -> bool:
            if self.watch_contention and self._lock.locked():
                self.waiting.set()
            self._lock.acquire()
            self.owner = threading.get_ident()
            return True

        def __exit__(self, exc_type: object, exc: object, tb: object) -> None:
            self.owner = None
            self._lock.release()

    def run_recheck_direction(initial_status: int, refreshed_status: int) -> None:
        now_box = [base_ts]
        next_status = [initial_status]
        clock_saw_locked: list[bool] = []
        observed_lock = _NotifyContendedLock()

        t1_in_transport = threading.Event()
        release_t1 = threading.Event()
        t2_contended_flight = threading.Event()
        t2_holds_flight_lock = threading.Event()
        allow_t2_recheck = threading.Event()
        state_lock = real_lock()
        transport_calls = 0

        class _FlightRecheckLock:
            def __init__(self) -> None:
                self._lock = real_lock()
                self._enters = 0
                self._holder_count = 0

            def __enter__(self) -> bool:
                with state_lock:
                    self._enters += 1
                    entry_num = self._enters
                    if self._holder_count > 0:
                        t2_contended_flight.set()
                self._lock.acquire()
                with state_lock:
                    self._holder_count += 1
                if entry_num == 2:
                    t2_holds_flight_lock.set()
                    assert allow_t2_recheck.wait(timeout=5.0)
                return True

            def __exit__(self, exc_type: object, exc: object, tb: object) -> None:
                with state_lock:
                    self._holder_count -= 1
                self._lock.release()

        def clock() -> float:
            clock_saw_locked.append(observed_lock.owner == threading.get_ident())
            return now_box[0]

        def transport(url: str, *, timeout: float) -> tuple[int, bytes]:
            nonlocal transport_calls
            with state_lock:
                transport_calls += 1
                call_num = transport_calls
            if call_num == 1:
                t1_in_transport.set()
                assert release_t1.wait(timeout=5.0)
            if next_status[0] == 200:
                return 200, json.dumps({"keys": [jwk]}).encode("utf-8")
            return 404, b'{"detail":"unknown kid"}'

        auth = CredentialVaultCallerAuth(
            jwks_base="https://server.internal/v1/credential-vault",
            expected_aud=case["expected_aud"],
            transport=transport,
            now=clock,
            max_cache_age=10.0,
            negative_ttl=10.0,
        )
        auth._client._lock = observed_lock  # type: ignore[assignment]
        monkeypatch.setattr(
            jwks_mod,
            "threading",
            types.SimpleNamespace(
                Lock=_FlightRecheckLock,
                BoundedSemaphore=threading.BoundedSemaphore,
            ),
        )

        t1_results: list[str] = []
        t1_errors: list[BaseException] = []
        t2_results: list[str] = []
        t2_errors: list[BaseException] = []

        def run_t1() -> None:
            try:
                t1_results.append(
                    auth.verify_caller(
                        case["credential"], document_subject=case["document_subject"]
                    )
                )
            except BaseException as exc:
                t1_errors.append(exc)

        def run_t2() -> None:
            try:
                t2_results.append(
                    auth.verify_caller(
                        case["credential"], document_subject=case["document_subject"]
                    )
                )
            except BaseException as exc:
                t2_errors.append(exc)

        t1 = threading.Thread(target=run_t1)
        t2 = threading.Thread(target=run_t2)
        try:
            t1.start()
            assert t1_in_transport.wait(timeout=5.0)

            # Queue t2 behind t1 on the same per-kid flight lock.
            t2.start()
            assert t2_contended_flight.wait(timeout=5.0)

            # Complete t1 at t = base_ts so it populates the cache and hands flight.lock to t2.
            release_t1.set()
            t1.join(timeout=5.0)
            assert not t1.is_alive()
            assert t2_holds_flight_lock.wait(timeout=5.0)
            assert auth.jwks_fetch_count == 1

            # Block t2's post-flight-lock cache recheck on self._lock at t = base_ts + 9,
            # then advance past TTL (t = base_ts + 11) before releasing self._lock.
            now_box[0] = base_ts + 9.0
            next_status[0] = refreshed_status
            with observed_lock:
                observed_lock.watch_contention = True
                allow_t2_recheck.set()
                assert observed_lock.waiting.wait(timeout=5.0)
                now_box[0] = base_ts + 11.0
                observed_lock.watch_contention = False

            t2.join(timeout=5.0)
            assert not t2.is_alive()
        finally:
            release_t1.set()
            allow_t2_recheck.set()
            monkeypatch.setattr(jwks_mod, "threading", threading)
            for thread in (t1, t2):
                if thread.is_alive():
                    thread.join(timeout=5.0)

        if initial_status == 404:
            assert t1_results == []
            assert len(t1_errors) == 1
            assert isinstance(t1_errors[0], VerifyError)
            assert t1_errors[0].code == "unknown_kid"
        else:
            assert t1_errors == []
            assert t1_results == [case["document_subject"]]

        if refreshed_status == 404:
            assert t2_results == []
            assert len(t2_errors) == 1
            assert isinstance(t2_errors[0], VerifyError)
            assert t2_errors[0].code == "unknown_kid"
            assert case["kid"] in auth._client._misses
            assert case["kid"] not in auth._client._keys
        else:
            assert t2_errors == []
            assert t2_results == [case["document_subject"]]
            assert case["kid"] in auth._client._keys
            assert case["kid"] not in auth._client._misses

        assert auth.jwks_fetch_count == 2
        assert auth._client._inflight == {}
        assert not any(clock_saw_locked), "now() callback must never run while holding self._lock"

    # Positive cache -> 404 revocation across post-flight-lock recheck.
    run_recheck_direction(200, 404)
    # Negative cache -> 200 recovery across post-flight-lock recheck.
    run_recheck_direction(404, 200)
