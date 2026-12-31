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
"""Shared HTTP-level secure-access assertions for BatchSandbox and Fast Sandbox E2E tests."""

from __future__ import annotations

import asyncio
import time
from typing import Any

import httpx
import pytest
from opensandbox.exceptions import SandboxApiException

SECURE_ACCESS_HEADER = "OpenSandbox-Secure-Access"
EXECD_ACCESS_TOKEN_HEADER = "X-EXECD-ACCESS-TOKEN"
INGRESS_ROUTE_HEADER = "OpenSandbox-Ingress-To"

SHORT_SIGNED_TTL_SECONDS = 8
SHORT_SIGNED_MIN_REMAINING_SECONDS = 3.0
SHORT_SIGNED_MAX_MINT_ATTEMPTS = 3
SHORT_SIGNED_EXPIRY_GRACE_SECONDS = 1.5


def header_value(headers: dict[str, str] | None, name: str) -> str | None:
    if not headers:
        return None
    target = name.lower()
    for key, value in headers.items():
        if key.lower() == target:
            return value
    return None


def strip_headers(headers: dict[str, str] | None, *names: str) -> dict[str, str]:
    drop = {name.lower() for name in names}
    return {
        key: value
        for key, value in (headers or {}).items()
        if key.lower() not in drop
    }


def endpoint_url(endpoint_str: str, path: str, protocol: str) -> str:
    base = endpoint_str.rstrip("/")
    if not base.startswith(("http://", "https://")):
        base = f"{protocol}://{base}"
    normalized_path = path if path.startswith("/") else f"/{path}"
    return f"{base}{normalized_path}"


def signed_route_token(endpoint: Any) -> str:
    route_hdr = header_value(endpoint.headers, INGRESS_ROUTE_HEADER)
    if route_hdr:
        return route_hdr
    raw = endpoint.endpoint
    if "://" in raw:
        raw = raw.split("://", 1)[1]
    if "/" in raw:
        route_path = raw.split("/", 1)[1].strip("/")
        if route_path:
            return route_path
    return raw.rstrip("/")


def _flip_first_char(value: str, primary: str, alternate: str) -> str:
    assert value, "expected non-empty signature segment to tamper"
    replacement = alternate if value[0] == primary else primary
    return replacement + value[1:]


def _tamper_signed_host_route(route_value: str, *, require_domain: bool = False) -> str:
    if route_value.startswith("f2."):
        parts = route_value.split(".")
        assert len(parts) >= 7, f"unexpected f2 route scope: {route_value!r}"
        parts[6] = _flip_first_char(parts[6], "A", "B")
        return ".".join(parts)
    label, sep, rest = route_value.partition(".")
    if require_domain:
        assert sep and rest, f"unexpected wildcard signed endpoint: {route_value!r}"
    prefix, dash, sig = label.rpartition("-")
    assert dash and sig, f"unexpected signed host route: {route_value!r}"
    tampered_label = f"{prefix}-{_flip_first_char(sig, '0', '1')}"
    return f"{tampered_label}{sep}{rest}" if sep else tampered_label


def tamper_signed_endpoint(endpoint: Any) -> tuple[str, dict[str, str]]:
    """Return a (endpoint_str, headers) pair with a corrupted route signature."""
    base_headers = strip_headers(endpoint.headers, SECURE_ACCESS_HEADER)
    route_hdr = header_value(base_headers, INGRESS_ROUTE_HEADER)
    if route_hdr:
        tampered_route = _tamper_signed_host_route(route_hdr)
        tampered_headers = strip_headers(base_headers, INGRESS_ROUTE_HEADER)
        tampered_headers[INGRESS_ROUTE_HEADER] = tampered_route
        return endpoint.endpoint, tampered_headers

    raw = endpoint.endpoint
    scheme_prefix = ""
    if "://" in raw:
        scheme, raw = raw.split("://", 1)
        scheme_prefix = f"{scheme}://"
    host, slash, route_path = raw.partition("/")
    route_path = route_path.strip("/")
    if not route_path:
        tampered_host = _tamper_signed_host_route(host, require_domain=True)
        return f"{scheme_prefix}{tampered_host}", base_headers

    if route_path.startswith("f2."):
        scope, scope_slash, tail = route_path.partition("/")
        parts = scope.split(".")
        assert len(parts) == 7, f"unexpected f2 URI route scope: {scope!r}"
        parts[6] = _flip_first_char(parts[6], "A", "B")
        tampered_path = f"{'.'.join(parts)}{scope_slash}{tail}" if scope_slash else ".".join(parts)
    else:
        segments = route_path.split("/")
        assert len(segments) >= 4, f"unexpected signed URI route: {route_path!r}"
        segments[3] = _flip_first_char(segments[3], "0", "1")
        tampered_path = "/".join(segments)
    return f"{scheme_prefix}{host}/{tampered_path}", base_headers


def _validate_endpoint_headers(
    ep_execd: Any,
    ep_user: Any,
    *,
    expect_execd_token: bool,
) -> tuple[str, str | None]:
    token = header_value(ep_execd.headers, SECURE_ACCESS_HEADER)
    assert token and token.strip(), (
        f"secureAccess endpoint(44772) must return non-empty {SECURE_ACCESS_HEADER}"
    )
    user_token = header_value(ep_user.headers, SECURE_ACCESS_HEADER)
    assert user_token == token, (
        "all ports for a secured sandbox must share the same static secure-access token"
    )
    assert header_value(ep_user.headers, EXECD_ACCESS_TOKEN_HEADER) is None, (
        f"non-execd port 8080 must not expose {EXECD_ACCESS_TOKEN_HEADER}"
    )
    execd_token = header_value(ep_execd.headers, EXECD_ACCESS_TOKEN_HEADER)
    if expect_execd_token:
        assert execd_token and execd_token.strip(), (
            f"expected {EXECD_ACCESS_TOKEN_HEADER} on execd endpoint(44772)"
        )
    return token, execd_token


def _validate_signed_endpoint_shape(
    ep_execd: Any,
    signed_ep: Any,
    *,
    expected_signed_prefix: str | None,
) -> None:
    assert signed_ep is not None and signed_ep.endpoint
    assert signed_ep.headers != ep_execd.headers or signed_ep.endpoint != ep_execd.endpoint, (
        "signed endpoint must differ from unsigned endpoint in headers or URL"
    )
    assert header_value(signed_ep.headers, SECURE_ACCESS_HEADER) is None, (
        f"signed endpoint must not embed static {SECURE_ACCESS_HEADER}"
    )
    if expected_signed_prefix is not None:
        route_tok = signed_route_token(signed_ep)
        assert route_tok.startswith(expected_signed_prefix), (
            f"expected signed route token starting with {expected_signed_prefix!r}, got {route_tok!r}"
        )


def assert_secure_access_sync(
    sandbox: Any,
    *,
    protocol: str,
    expect_execd_token: bool = False,
    expected_signed_prefix: str | None = None,
) -> tuple[str, str | None]:
    """Assert static-token, execd-token, and signed-URL enforcement via sync SDK."""
    ep_execd = sandbox.get_endpoint(44772)
    ep_user = sandbox.get_endpoint(8080)
    token, execd_token = _validate_endpoint_headers(
        ep_execd, ep_user, expect_execd_token=expect_execd_token
    )

    signed_ep = sandbox.get_signed_endpoint(44772, int(time.time()) + 300)
    _validate_signed_endpoint_shape(
        ep_execd, signed_ep, expected_signed_prefix=expected_signed_prefix
    )

    ping_url = endpoint_url(ep_execd.endpoint, "/ping", protocol)
    signed_ping_url = endpoint_url(signed_ep.endpoint, "/ping", protocol)
    tampered_ep, tampered_headers = tamper_signed_endpoint(signed_ep)
    tampered_ping_url = endpoint_url(tampered_ep, "/ping", protocol)

    with httpx.Client(
        trust_env=False,
        timeout=30,
        limits=httpx.Limits(max_keepalive_connections=0),
    ) as client:
        # Static header enforcement on gateway /ping
        missing = client.get(
            ping_url, headers=strip_headers(ep_execd.headers, SECURE_ACCESS_HEADER)
        )
        assert missing.status_code == 401, f"missing token must return 401, got {missing.status_code}"

        wrong = client.get(
            ping_url,
            headers={
                **strip_headers(ep_execd.headers, SECURE_ACCESS_HEADER),
                SECURE_ACCESS_HEADER: "definitely-wrong-token",
            },
        )
        assert wrong.status_code == 401, f"wrong token must return 401, got {wrong.status_code}"

        ok = client.get(ping_url, headers=dict(ep_execd.headers or {}))
        assert ok.status_code == 200, f"valid token /ping failed: HTTP {ok.status_code}"

        # Signed endpoint enforcement on gateway /ping
        signed_ok = client.get(signed_ping_url, headers=dict(signed_ep.headers or {}))
        assert signed_ok.status_code == 200, (
            f"valid signed endpoint /ping failed: HTTP {signed_ok.status_code}"
        )

        # Wrong static header must fail closed even on a valid signed route (no fallback).
        wrong_on_signed = client.get(
            signed_ping_url,
            headers={
                **dict(signed_ep.headers or {}),
                SECURE_ACCESS_HEADER: "definitely-wrong-token",
            },
        )
        assert wrong_on_signed.status_code == 401, (
            f"wrong static header on signed route must return 401, got {wrong_on_signed.status_code}"
        )

        tampered = client.get(tampered_ping_url, headers=tampered_headers)
        assert tampered.status_code == 401, (
            f"tampered signed route must return 401, got {tampered.status_code}"
        )

        # Guest execd token enforcement on authenticated /metrics endpoint
        if execd_token is not None:
            metrics_url = endpoint_url(ep_execd.endpoint, "/metrics", protocol)
            no_execd = client.get(
                metrics_url,
                headers=strip_headers(ep_execd.headers, EXECD_ACCESS_TOKEN_HEADER),
            )
            assert no_execd.status_code == 401, (
                f"missing {EXECD_ACCESS_TOKEN_HEADER} on /metrics must return 401, got {no_execd.status_code}"
            )
            bad_execd = client.get(
                metrics_url,
                headers={
                    **strip_headers(ep_execd.headers, EXECD_ACCESS_TOKEN_HEADER),
                    EXECD_ACCESS_TOKEN_HEADER: "wrong-execd-token",
                },
            )
            assert bad_execd.status_code == 401, (
                f"wrong {EXECD_ACCESS_TOKEN_HEADER} on /metrics must return 401, got {bad_execd.status_code}"
            )
            ok_execd = client.get(metrics_url, headers=dict(ep_execd.headers or {}))
            assert ok_execd.status_code == 200, (
                f"valid {EXECD_ACCESS_TOKEN_HEADER} on /metrics failed: HTTP {ok_execd.status_code}"
            )

        # Past expires rejected by server (400)
        with pytest.raises(SandboxApiException) as exc_info:
            sandbox.get_signed_endpoint(44772, int(time.time()) - 60)
        assert exc_info.value.status_code == 400

        # Short-lived signed endpoint works before expiry and fails (401) after expiry.
        # Re-mint if request queueing/retries consume the headroom before the 200 probe.
        short_exp: int | None = None
        short_url = ""
        short_headers: dict[str, str] = {}
        for attempt in range(SHORT_SIGNED_MAX_MINT_ATTEMPTS):
            has_more = attempt + 1 < SHORT_SIGNED_MAX_MINT_ATTEMPTS
            candidate_exp = int(time.time()) + SHORT_SIGNED_TTL_SECONDS
            try:
                short_ep = sandbox.get_signed_endpoint(44772, candidate_exp)
            except SandboxApiException as exc:
                if exc.status_code == 400 and time.time() >= candidate_exp - 1 and has_more:
                    continue
                raise
            if candidate_exp - time.time() < SHORT_SIGNED_MIN_REMAINING_SECONDS and has_more:
                continue
            candidate_url = endpoint_url(short_ep.endpoint, "/ping", protocol)
            candidate_headers = dict(short_ep.headers or {})
            before_exp = client.get(candidate_url, headers=candidate_headers)
            if before_exp.status_code == 200:
                short_exp = candidate_exp
                short_url = candidate_url
                short_headers = candidate_headers
                break
            if before_exp.status_code == 401 and time.time() >= candidate_exp - 1 and has_more:
                continue
            assert before_exp.status_code == 200, (
                f"short-lived signed endpoint failed before expiry: HTTP {before_exp.status_code}"
            )
        assert short_exp is not None, "failed to probe short-lived signed endpoint before expiry"
        sleep_for = short_exp + SHORT_SIGNED_EXPIRY_GRACE_SECONDS - time.time()
        if sleep_for > 0:
            time.sleep(sleep_for)
        try:
            after_exp = client.get(short_url, headers=short_headers)
        except httpx.TransportError:
            after_exp = client.get(short_url, headers=short_headers)
        assert after_exp.status_code == 401, (
            f"expired signed endpoint must return 401, got {after_exp.status_code}"
        )

    return token, execd_token


async def assert_secure_access_async(
    sandbox: Any,
    *,
    protocol: str,
    expect_execd_token: bool = False,
    expected_signed_prefix: str | None = None,
) -> tuple[str, str | None]:
    """Assert static-token, execd-token, and signed-URL enforcement via async SDK."""
    ep_execd = await sandbox.get_endpoint(44772)
    ep_user = await sandbox.get_endpoint(8080)
    token, execd_token = _validate_endpoint_headers(
        ep_execd, ep_user, expect_execd_token=expect_execd_token
    )

    signed_ep = await sandbox.get_signed_endpoint(44772, int(time.time()) + 300)
    _validate_signed_endpoint_shape(
        ep_execd, signed_ep, expected_signed_prefix=expected_signed_prefix
    )

    ping_url = endpoint_url(ep_execd.endpoint, "/ping", protocol)
    signed_ping_url = endpoint_url(signed_ep.endpoint, "/ping", protocol)
    tampered_ep, tampered_headers = tamper_signed_endpoint(signed_ep)
    tampered_ping_url = endpoint_url(tampered_ep, "/ping", protocol)

    async with httpx.AsyncClient(
        trust_env=False,
        timeout=30,
        limits=httpx.Limits(max_keepalive_connections=0),
    ) as client:
        missing = await client.get(
            ping_url, headers=strip_headers(ep_execd.headers, SECURE_ACCESS_HEADER)
        )
        assert missing.status_code == 401, f"missing token must return 401, got {missing.status_code}"

        wrong = await client.get(
            ping_url,
            headers={
                **strip_headers(ep_execd.headers, SECURE_ACCESS_HEADER),
                SECURE_ACCESS_HEADER: "definitely-wrong-token",
            },
        )
        assert wrong.status_code == 401, f"wrong token must return 401, got {wrong.status_code}"

        ok = await client.get(ping_url, headers=dict(ep_execd.headers or {}))
        assert ok.status_code == 200, f"valid token /ping failed: HTTP {ok.status_code}"

        signed_ok = await client.get(signed_ping_url, headers=dict(signed_ep.headers or {}))
        assert signed_ok.status_code == 200, (
            f"valid signed endpoint /ping failed: HTTP {signed_ok.status_code}"
        )

        wrong_on_signed = await client.get(
            signed_ping_url,
            headers={
                **dict(signed_ep.headers or {}),
                SECURE_ACCESS_HEADER: "definitely-wrong-token",
            },
        )
        assert wrong_on_signed.status_code == 401, (
            f"wrong static header on signed route must return 401, got {wrong_on_signed.status_code}"
        )

        tampered = await client.get(tampered_ping_url, headers=tampered_headers)
        assert tampered.status_code == 401, (
            f"tampered signed route must return 401, got {tampered.status_code}"
        )

        if execd_token is not None:
            metrics_url = endpoint_url(ep_execd.endpoint, "/metrics", protocol)
            no_execd = await client.get(
                metrics_url,
                headers=strip_headers(ep_execd.headers, EXECD_ACCESS_TOKEN_HEADER),
            )
            assert no_execd.status_code == 401, (
                f"missing {EXECD_ACCESS_TOKEN_HEADER} on /metrics must return 401, got {no_execd.status_code}"
            )
            bad_execd = await client.get(
                metrics_url,
                headers={
                    **strip_headers(ep_execd.headers, EXECD_ACCESS_TOKEN_HEADER),
                    EXECD_ACCESS_TOKEN_HEADER: "wrong-execd-token",
                },
            )
            assert bad_execd.status_code == 401, (
                f"wrong {EXECD_ACCESS_TOKEN_HEADER} on /metrics must return 401, got {bad_execd.status_code}"
            )
            ok_execd = await client.get(metrics_url, headers=dict(ep_execd.headers or {}))
            assert ok_execd.status_code == 200, (
                f"valid {EXECD_ACCESS_TOKEN_HEADER} on /metrics failed: HTTP {ok_execd.status_code}"
            )

        with pytest.raises(SandboxApiException) as exc_info:
            await sandbox.get_signed_endpoint(44772, int(time.time()) - 60)
        assert exc_info.value.status_code == 400

        short_exp: int | None = None
        short_url = ""
        short_headers: dict[str, str] = {}
        for attempt in range(SHORT_SIGNED_MAX_MINT_ATTEMPTS):
            has_more = attempt + 1 < SHORT_SIGNED_MAX_MINT_ATTEMPTS
            candidate_exp = int(time.time()) + SHORT_SIGNED_TTL_SECONDS
            try:
                short_ep = await sandbox.get_signed_endpoint(44772, candidate_exp)
            except SandboxApiException as exc:
                if exc.status_code == 400 and time.time() >= candidate_exp - 1 and has_more:
                    continue
                raise
            if candidate_exp - time.time() < SHORT_SIGNED_MIN_REMAINING_SECONDS and has_more:
                continue
            candidate_url = endpoint_url(short_ep.endpoint, "/ping", protocol)
            candidate_headers = dict(short_ep.headers or {})
            before_exp = await client.get(candidate_url, headers=candidate_headers)
            if before_exp.status_code == 200:
                short_exp = candidate_exp
                short_url = candidate_url
                short_headers = candidate_headers
                break
            if before_exp.status_code == 401 and time.time() >= candidate_exp - 1 and has_more:
                continue
            assert before_exp.status_code == 200, (
                f"short-lived signed endpoint failed before expiry: HTTP {before_exp.status_code}"
            )
        assert short_exp is not None, "failed to probe short-lived signed endpoint before expiry"
        sleep_for = short_exp + SHORT_SIGNED_EXPIRY_GRACE_SECONDS - time.time()
        if sleep_for > 0:
            await asyncio.sleep(sleep_for)
        try:
            after_exp = await client.get(short_url, headers=short_headers)
        except httpx.TransportError:
            after_exp = await client.get(short_url, headers=short_headers)
        assert after_exp.status_code == 401, (
            f"expired signed endpoint must return 401, got {after_exp.status_code}"
        )

    return token, execd_token


async def assert_static_token_enforced_async(
    endpoint: Any,
    *,
    protocol: str,
    rejected_token: str = "definitely-wrong-token",
) -> None:
    """Assert an endpoint rejects missing/wrong static token (401) and accepts its own (200)."""
    ping_url = endpoint_url(endpoint.endpoint, "/ping", protocol)
    async with httpx.AsyncClient(trust_env=False, timeout=30) as client:
        missing = await client.get(
            ping_url, headers=strip_headers(endpoint.headers, SECURE_ACCESS_HEADER)
        )
        assert missing.status_code == 401, f"missing token must return 401, got {missing.status_code}"

        wrong = await client.get(
            ping_url,
            headers={
                **strip_headers(endpoint.headers, SECURE_ACCESS_HEADER),
                SECURE_ACCESS_HEADER: rejected_token,
            },
        )
        assert wrong.status_code == 401, f"rejected token must return 401, got {wrong.status_code}"

        ok = await client.get(ping_url, headers=dict(endpoint.headers or {}))
        assert ok.status_code == 200, f"valid token /ping failed: HTTP {ok.status_code}"


async def assert_paused_wake_requires_secure_access_async(
    endpoint: Any,
    manager: Any,
    sandbox_id: str,
    *,
    protocol: str,
) -> None:
    """Verify unauthenticated requests to a paused secured sandbox fail with 401 without waking it."""
    ping_url = endpoint_url(endpoint.endpoint, "/ping", protocol)
    async with httpx.AsyncClient(trust_env=False, timeout=30) as client:
        missing = await client.get(
            ping_url, headers=strip_headers(endpoint.headers, SECURE_ACCESS_HEADER)
        )
        assert missing.status_code == 401, (
            f"unauthenticated wake attempt must return 401, got {missing.status_code}"
        )

        wrong = await client.get(
            ping_url,
            headers={
                **strip_headers(endpoint.headers, SECURE_ACCESS_HEADER),
                SECURE_ACCESS_HEADER: "definitely-wrong-token",
            },
        )
        assert wrong.status_code == 401, (
            f"wrong-token wake attempt must return 401, got {wrong.status_code}"
        )

    await asyncio.sleep(2)
    info = await manager.get_sandbox_info(sandbox_id)
    assert info.status.state == "Paused", (
        f"unauthorized gateway traffic woke paused sandbox {sandbox_id}: state={info.status.state}"
    )
