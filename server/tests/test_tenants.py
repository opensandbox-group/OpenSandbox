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

import threading
import time
from pathlib import Path
from typing import Any, List, Optional
from unittest.mock import MagicMock

import pytest

from opensandbox_server.tenants import (
    validate_tenant_config,
    validate_tenant_namespaces,
    validate_tenant_namespaces_on_startup,
)
from opensandbox_server.tenants.context import get_current_tenant, set_current_tenant
from opensandbox_server.tenants.file_provider import (
    FileTenantProvider,
    _build_lookup_dict,
    _parse_tenants_file,
    resolve_tenants_path,
)
from opensandbox_server.tenants.http_provider import (
    HTTPTenantProvider,
    HTTPTenantProviderConfig,
)
from opensandbox_server.tenants.models import TenantEntry
from opensandbox_server.tenants.provider import TenantProviderUnavailable


SAMPLE_TOML = """\
[[tenants]]
name = "team-alpha"
namespace = "ns-alpha"
api_keys = ["key-alpha-1", "key-alpha-2"]

[[tenants]]
name = "team-beta"
namespace = "ns-beta"
api_keys = ["key-beta-1"]
"""

DUPLICATE_KEY_TOML = """\
[[tenants]]
name = "team-a"
namespace = "ns-a"
api_keys = ["shared-key"]

[[tenants]]
name = "team-b"
namespace = "ns-b"
api_keys = ["shared-key"]
"""

EMPTY_KEYS_TOML = """\
[[tenants]]
name = "team-empty"
namespace = "ns-empty"
api_keys = []
"""


def test_context_default_is_none():
    assert get_current_tenant() is None


def test_context_set_and_get():
    entry = TenantEntry(name="t", namespace="ns-t", api_keys=("k",))
    set_current_tenant(entry)
    assert get_current_tenant() is entry
    set_current_tenant(None)
    assert get_current_tenant() is None


def test_resolve_tenants_path_explicit():
    p = resolve_tenants_path("/etc/tenants.toml")
    assert p == Path("/etc/tenants.toml")


def test_resolve_tenants_path_env(monkeypatch):
    monkeypatch.setenv("SANDBOX_TENANTS_CONFIG_PATH", "/tmp/custom.toml")
    assert resolve_tenants_path() == Path("/tmp/custom.toml")


def test_resolve_tenants_path_default(monkeypatch):
    monkeypatch.delenv("SANDBOX_TENANTS_CONFIG_PATH", raising=False)
    p = resolve_tenants_path()
    assert p == Path.home() / ".opensandbox" / "tenants.toml"


def test_parse_tenants_file(tmp_path):
    f = tmp_path / "tenants.toml"
    f.write_text(SAMPLE_TOML)
    entries = _parse_tenants_file(f)
    assert len(entries) == 2
    assert entries[0].name == "team-alpha"
    assert entries[0].namespace == "ns-alpha"
    assert entries[0].api_keys == ("key-alpha-1", "key-alpha-2")
    assert entries[1].name == "team-beta"


def test_parse_tenants_file_duplicate_key(tmp_path):
    f = tmp_path / "tenants.toml"
    f.write_text(DUPLICATE_KEY_TOML)
    with pytest.raises(ValueError, match="Duplicate api_key"):
        _parse_tenants_file(f)


def test_parse_tenants_file_empty_keys(tmp_path):
    f = tmp_path / "tenants.toml"
    f.write_text(EMPTY_KEYS_TOML)
    with pytest.raises(ValueError, match="no api_keys"):
        _parse_tenants_file(f)


def test_build_lookup_dict():
    entries = [
        TenantEntry(name="a", namespace="ns-a", api_keys=("k1", "k2")),
        TenantEntry(name="b", namespace="ns-b", api_keys=("k3",)),
    ]
    lookup = _build_lookup_dict(entries)
    assert lookup["k1"].name == "a"
    assert lookup["k2"].name == "a"
    assert lookup["k3"].name == "b"
    assert "k4" not in lookup


def test_file_provider_start_and_lookup(tmp_path):
    f = tmp_path / "tenants.toml"
    f.write_text(SAMPLE_TOML)
    provider = FileTenantProvider(f)
    provider.start()
    try:
        assert provider.ready()
        result = provider.lookup("key-alpha-1")
        assert result is not None
        assert result.namespace == "ns-alpha"
        assert provider.lookup("nonexistent") is None
    finally:
        provider.close()


def test_file_provider_list_tenants(tmp_path):
    f = tmp_path / "tenants.toml"
    f.write_text(SAMPLE_TOML)
    provider = FileTenantProvider(f)
    provider.start()
    try:
        tenants = provider.list_tenants()
        assert len(tenants) == 2
        names = {t.name for t in tenants}
        assert names == {"team-alpha", "team-beta"}
    finally:
        provider.close()


def test_file_provider_start_file_not_found(tmp_path):
    provider = FileTenantProvider(tmp_path / "missing.toml")
    with pytest.raises(FileNotFoundError):
        provider.start()


def test_file_provider_hot_reload(tmp_path):
    f = tmp_path / "tenants.toml"
    f.write_text(SAMPLE_TOML)
    provider = FileTenantProvider(f)
    provider.start()
    try:
        assert provider.lookup("key-new") is None
        time.sleep(0.05)
        f.write_text("""\
[[tenants]]
name = "team-new"
namespace = "ns-new"
api_keys = ["key-new"]
""")
        provider._reload()
        assert provider.lookup("key-new") is not None
        assert provider.lookup("key-new").namespace == "ns-new"
        assert provider.lookup("key-alpha-1") is None
    finally:
        provider.close()


def test_file_provider_reload_bad_file_keeps_previous(tmp_path):
    f = tmp_path / "tenants.toml"
    f.write_text(SAMPLE_TOML)
    provider = FileTenantProvider(f)
    provider.start()
    try:
        f.write_text("invalid toml [[[")
        provider._reload()
        assert provider.lookup("key-alpha-1") is not None
    finally:
        provider.close()


def test_file_provider_reload_deleted_clears(tmp_path):
    f = tmp_path / "tenants.toml"
    f.write_text(SAMPLE_TOML)
    provider = FileTenantProvider(f)
    provider.start()
    try:
        f.unlink()
        provider._reload()
        assert provider.lookup("key-alpha-1") is None
        assert provider.list_tenants() == []
    finally:
        provider.close()


def test_file_provider_on_reload_callback(tmp_path):
    f = tmp_path / "tenants.toml"
    f.write_text(SAMPLE_TOML)
    provider = FileTenantProvider(f)
    provider.start()
    calls = []
    provider.on_reload(lambda entries: calls.append(entries))
    try:
        f.write_text(SAMPLE_TOML)
        provider._reload()
        assert len(calls) == 1
        assert len(calls[0]) == 2
    finally:
        provider.close()


def test_http_provider_start_close():
    cfg = HTTPTenantProviderConfig(endpoint="http://localhost:9999/tenants")
    provider = HTTPTenantProvider(cfg)
    assert not provider.ready()
    provider.start()
    assert provider.ready()
    provider.close()
    assert not provider.ready()


def test_http_provider_lookup_cache_hit():
    cfg = HTTPTenantProviderConfig(endpoint="http://localhost:9999/tenants")
    provider = HTTPTenantProvider(cfg)
    provider.start()
    try:
        from opensandbox_server.tenants.http_provider import _CacheEntry

        entry = TenantEntry(name="cached", namespace="ns-cached", api_keys=("key-c",))
        provider._cache["key-c"] = _CacheEntry(
            tenant=entry, fetched_at=time.monotonic(), ttl=300
        )
        result = provider.lookup("key-c")
        assert result is not None
        assert result.namespace == "ns-cached"
    finally:
        provider.close()


def test_http_provider_lookup_cache_miss_fetch(monkeypatch):
    cfg = HTTPTenantProviderConfig(endpoint="http://localhost:9999/tenants")
    provider = HTTPTenantProvider(cfg)
    provider.start()
    try:
        mock_response = MagicMock()
        mock_response.status_code = 200
        mock_response.json.return_value = {"namespace": "ns-fetched", "ttl": 60}
        mock_response.raise_for_status = MagicMock()

        provider._client.get = MagicMock(return_value=mock_response)
        result = provider.lookup("key-fetch")
        assert result is not None
        assert result.namespace == "ns-fetched"
        assert "key-fetch" in provider._cache
    finally:
        provider.close()


@pytest.mark.parametrize("ttl", [None, "soon", float("inf"), float("nan"), -5, [60]])
def test_http_provider_malformed_ttl_falls_back_to_default(ttl):
    cfg = HTTPTenantProviderConfig(endpoint="http://localhost:9999/tenants")
    provider = HTTPTenantProvider(cfg)
    provider.start()
    try:
        mock_response = MagicMock()
        mock_response.status_code = 200
        mock_response.json.return_value = {"namespace": "ns-fetched", "ttl": ttl}
        mock_response.raise_for_status = MagicMock()

        provider._client.get = MagicMock(return_value=mock_response)
        result = provider.lookup("key-ttl")
        assert result is not None
        assert result.namespace == "ns-fetched"
        assert provider._cache["key-ttl"].ttl == 30
    finally:
        provider.close()


def test_http_provider_lookup_401_returns_none(monkeypatch):
    cfg = HTTPTenantProviderConfig(endpoint="http://localhost:9999/tenants")
    provider = HTTPTenantProvider(cfg)
    provider.start()
    try:
        mock_response = MagicMock()
        mock_response.status_code = 401

        provider._client.get = MagicMock(return_value=mock_response)
        result = provider.lookup("bad-key")
        assert result is None
    finally:
        provider.close()


def test_http_provider_lookup_network_error_raises_unavailable():
    cfg = HTTPTenantProviderConfig(endpoint="http://localhost:9999/tenants")
    provider = HTTPTenantProvider(cfg)
    provider.start()
    try:
        provider._client.get = MagicMock(side_effect=Exception("connection refused"))
        with pytest.raises(TenantProviderUnavailable):
            provider.lookup("any-key")
    finally:
        provider.close()


def test_http_provider_stale_cache_served_on_error():
    cfg = HTTPTenantProviderConfig(
        endpoint="http://localhost:9999/tenants",
        max_stale_seconds=300.0,
    )
    provider = HTTPTenantProvider(cfg)
    provider.start()
    try:
        from opensandbox_server.tenants.http_provider import _CacheEntry

        entry = TenantEntry(name="stale", namespace="ns-stale", api_keys=("key-s",))
        # TTL expired (fetched 10s ago, TTL=1s) but within max_stale
        provider._cache["key-s"] = _CacheEntry(
            tenant=entry, fetched_at=time.monotonic() - 10, ttl=1
        )
        provider._client.get = MagicMock(side_effect=Exception("timeout"))
        result = provider.lookup("key-s")
        assert result is not None
        assert result.namespace == "ns-stale"
    finally:
        provider.close()


def test_http_provider_stale_beyond_max_stale_raises():
    cfg = HTTPTenantProviderConfig(
        endpoint="http://localhost:9999/tenants",
        max_stale_seconds=5.0,
    )
    provider = HTTPTenantProvider(cfg)
    provider.start()
    try:
        from opensandbox_server.tenants.http_provider import _CacheEntry

        entry = TenantEntry(name="old", namespace="ns-old", api_keys=("key-o",))
        # Fetched 100s ago, TTL=1, max_stale=5 → age(100) > ttl(1)+max_stale(5) → reject
        provider._cache["key-o"] = _CacheEntry(
            tenant=entry, fetched_at=time.monotonic() - 100, ttl=1
        )
        provider._client.get = MagicMock(side_effect=Exception("timeout"))
        with pytest.raises(TenantProviderUnavailable):
            provider.lookup("key-o")
    finally:
        provider.close()


def test_http_provider_list_tenants():
    cfg = HTTPTenantProviderConfig(endpoint="http://localhost:9999/tenants")
    provider = HTTPTenantProvider(cfg)
    provider.start()
    try:
        from opensandbox_server.tenants.http_provider import _CacheEntry

        e1 = TenantEntry(name="t1", namespace="ns-1", api_keys=("k1",))
        e2 = TenantEntry(name="t2", namespace="ns-2", api_keys=("k2",))
        provider._cache["k1"] = _CacheEntry(tenant=e1, fetched_at=time.monotonic(), ttl=60)
        provider._cache["k2"] = _CacheEntry(tenant=e2, fetched_at=time.monotonic(), ttl=60)
        tenants = provider.list_tenants()
        names = {t.name for t in tenants}
        assert names == {"t1", "t2"}
    finally:
        provider.close()


def test_http_provider_expired_cache_refresh_success():
    cfg = HTTPTenantProviderConfig(endpoint="http://localhost:9999/tenants")
    provider = HTTPTenantProvider(cfg)
    provider.start()
    try:
        from opensandbox_server.tenants.http_provider import _CacheEntry

        entry = TenantEntry(name="old", namespace="ns-old", api_keys=("key-r",))
        provider._cache["key-r"] = _CacheEntry(
            tenant=entry, fetched_at=time.monotonic() - 100, ttl=1
        )

        mock_response = MagicMock()
        mock_response.status_code = 200
        mock_response.json.return_value = {"namespace": "ns-refreshed", "ttl": 60}
        mock_response.raise_for_status = MagicMock()
        provider._client.get = MagicMock(return_value=mock_response)

        result = provider.lookup("key-r")
        assert result is not None
        assert result.namespace == "ns-refreshed"
    finally:
        provider.close()


def test_http_provider_expired_401_clears_cache():
    cfg = HTTPTenantProviderConfig(endpoint="http://localhost:9999/tenants")
    provider = HTTPTenantProvider(cfg)
    provider.start()
    try:
        from opensandbox_server.tenants.http_provider import _CacheEntry

        entry = TenantEntry(name="revoked", namespace="ns-r", api_keys=("key-rev",))
        provider._cache["key-rev"] = _CacheEntry(
            tenant=entry, fetched_at=time.monotonic() - 100, ttl=1
        )

        mock_response = MagicMock()
        mock_response.status_code = 401
        provider._client.get = MagicMock(return_value=mock_response)

        result = provider.lookup("key-rev")
        assert result is None
        assert "key-rev" not in provider._cache
    finally:
        provider.close()


def test_http_provider_auth_header():
    cfg = HTTPTenantProviderConfig(
        endpoint="http://localhost:9999/tenants",
        auth_header="X-Service-Token",
        auth_token="secret-123",
    )
    provider = HTTPTenantProvider(cfg)
    provider.start()
    try:
        mock_response = MagicMock()
        mock_response.status_code = 200
        mock_response.json.return_value = {"namespace": "ns-auth", "ttl": 30}
        mock_response.raise_for_status = MagicMock()
        provider._client.get = MagicMock(return_value=mock_response)

        provider.lookup("key-auth")
        call_kwargs = provider._client.get.call_args
        headers = call_kwargs.kwargs.get("headers") or call_kwargs[1].get("headers")
        assert headers["X-Service-Token"] == "secret-123"
        assert headers["OPEN-SANDBOX-API-KEY"] == "key-auth"
    finally:
        provider.close()


def test_validate_tenant_config_no_tenants():
    cfg = MagicMock()
    cfg.tenants = None
    validate_tenant_config(cfg)


def test_validate_tenant_config_docker_raises():
    cfg = MagicMock()
    cfg.tenants = MagicMock()
    cfg.runtime.type = "docker"
    with pytest.raises(ValueError, match="docker"):
        validate_tenant_config(cfg)


def test_validate_tenant_config_api_key_raises():
    cfg = MagicMock()
    cfg.tenants = MagicMock()
    cfg.runtime.type = "kubernetes"
    cfg.server.api_key = "some-key"
    with pytest.raises(ValueError, match="api_key"):
        validate_tenant_config(cfg)


def test_validate_tenant_config_ok():
    cfg = MagicMock()
    cfg.tenants = MagicMock()
    cfg.runtime.type = "kubernetes"
    cfg.server.api_key = None
    validate_tenant_config(cfg)


def _tenant(name: str, namespace: str) -> TenantEntry:
    return TenantEntry(name=name, namespace=namespace, api_keys=("k",))


def test_validate_tenant_namespaces_ok():
    core_v1 = MagicMock()
    tenants = [_tenant("alpha", "ns-alpha"), _tenant("beta", "ns-beta")]
    validate_tenant_namespaces(tenants, core_v1)
    assert core_v1.read_namespace.call_count == 2


def test_validate_tenant_namespaces_dedupes_shared_namespace():
    core_v1 = MagicMock()
    tenants = [_tenant("alpha", "shared"), _tenant("beta", "shared")]
    validate_tenant_namespaces(tenants, core_v1)
    assert core_v1.read_namespace.call_count == 1


def test_validate_tenant_namespaces_missing_raises():
    from kubernetes.client import ApiException

    core_v1 = MagicMock()
    core_v1.read_namespace.side_effect = ApiException(status=404)
    with pytest.raises(ValueError, match="does not exist"):
        validate_tenant_namespaces([_tenant("alpha", "ns-alpha")], core_v1)


def test_validate_tenant_namespaces_forbidden_raises():
    from kubernetes.client import ApiException

    core_v1 = MagicMock()
    core_v1.read_namespace.side_effect = ApiException(status=403)
    with pytest.raises(ValueError, match="not accessible"):
        validate_tenant_namespaces([_tenant("alpha", "ns-alpha")], core_v1)


def test_validate_tenant_namespaces_aggregates_failures():
    from kubernetes.client import ApiException

    core_v1 = MagicMock()

    def _read(name: str):
        if name == "ok":
            return MagicMock()
        raise ApiException(status=404)

    core_v1.read_namespace.side_effect = lambda name: _read(name)
    tenants = [
        _tenant("alpha", "ok"),
        _tenant("beta", "missing-1"),
        _tenant("gamma", "missing-2"),
    ]
    with pytest.raises(ValueError) as exc_info:
        validate_tenant_namespaces(tenants, core_v1)
    message = str(exc_info.value)
    assert "missing-1" in message
    assert "missing-2" in message


def test_startup_validation_file_provider_validates(tmp_path):
    f = tmp_path / "tenants.toml"
    f.write_text(SAMPLE_TOML)
    provider = FileTenantProvider(f)
    provider.start()
    try:
        assert provider.supports_enumeration
        core_v1 = MagicMock()
        validate_tenant_namespaces_on_startup(provider, core_v1)
        assert core_v1.read_namespace.call_count == 2
    finally:
        provider.close()


def test_startup_validation_file_provider_missing_raises(tmp_path):
    from kubernetes.client import ApiException

    f = tmp_path / "tenants.toml"
    f.write_text(SAMPLE_TOML)
    provider = FileTenantProvider(f)
    provider.start()
    try:
        core_v1 = MagicMock()
        core_v1.read_namespace.side_effect = ApiException(status=404)
        with pytest.raises(ValueError, match="does not exist"):
            validate_tenant_namespaces_on_startup(provider, core_v1)
    finally:
        provider.close()


def test_startup_validation_http_provider_skipped_with_warning(monkeypatch):
    cfg = HTTPTenantProviderConfig(endpoint="http://localhost:9999/tenants")
    provider = HTTPTenantProvider(cfg)
    provider.start()
    try:
        assert not provider.supports_enumeration
        core_v1 = MagicMock()

        warnings = []

        def _capture_warning(message: str, *args) -> None:
            warnings.append(message % args)

        monkeypatch.setattr(
            "opensandbox_server.tenants.logger.warning",
            _capture_warning,
        )
        validate_tenant_namespaces_on_startup(provider, core_v1)
        core_v1.read_namespace.assert_not_called()
        assert any(
            "Skipping tenant namespace startup validation" in message
            for message in warnings
        )
    finally:
        provider.close()


class _FakeMonotonicClock:
    """Thread-safe deterministic monotonic clock for singleflight simulations."""

    def __init__(self, initial: float = 1000.0) -> None:
        self._lock = threading.Lock()
        self._now = initial

    def __call__(self) -> float:
        with self._lock:
            return self._now

    def advance(self, delta: float) -> float:
        assert delta >= 0
        with self._lock:
            self._now += delta
            return self._now


def _run_lookup_thread(
    provider: HTTPTenantProvider,
    api_key: str,
) -> tuple[threading.Thread, dict[str, Any]]:
    outcome: dict[str, Any] = {}

    def _worker() -> None:
        try:
            outcome["result"] = provider.lookup(api_key)
        except BaseException as exc:  # noqa: BLE001 - capture exact exception in test harness
            outcome["error"] = exc

    t = threading.Thread(target=_worker, daemon=True)
    t.start()
    return t, outcome


def test_http_provider_close_during_lookup_keeps_cache_and_tenant_list_empty():
    cfg = HTTPTenantProviderConfig(endpoint="https://iam.internal/tenants")
    provider = HTTPTenantProvider(cfg)
    leader_in_http = threading.Event()
    release_leader = threading.Event()

    def _slow_iam_200(*args: Any, **kwargs: Any) -> Any:
        leader_in_http.set()
        assert release_leader.wait(timeout=5.0)
        response = MagicMock(status_code=200)
        response.json.return_value = {"namespace": "ns-late", "ttl": 60}
        return response

    provider.start()
    assert provider._client is not None
    provider._client.get = MagicMock(side_effect=_slow_iam_200)
    leader, outcome = _run_lookup_thread(provider, "key-late")
    try:
        assert leader_in_http.wait(timeout=5.0)
        assert "key-late" in provider._inflight
        provider.close()
        assert not provider._inflight
    finally:
        release_leader.set()
        leader.join(timeout=5.0)
        if provider.ready():
            provider.close()

    assert not leader.is_alive()
    expected = TenantEntry(name="ns-late", namespace="ns-late", api_keys=("key-late",))
    assert outcome == {"result": expected}
    assert not provider._cache
    assert provider.list_tenants() == []


def test_http_provider_sim_schedule1_expired_beyond_max_stale_waiter_timeout_rejects(
    monkeypatch,
):
    """Schedule 1: Cache age > ttl + max_stale_seconds; leader hits slow IAM returning 401;
    waiter times out first -> waiter MUST raise TenantProviderUnavailable, never return
    the expired/revoked TenantEntry."""
    from opensandbox_server.tenants import http_provider as hp

    clock = _FakeMonotonicClock(initial=1000.0)
    monkeypatch.setattr(hp.time, "monotonic", clock)

    cfg = HTTPTenantProviderConfig(
        endpoint="http://localhost:9999/tenants",
        max_stale_seconds=5.0,
        timeout_seconds=2.0,
    )
    provider = HTTPTenantProvider(cfg)
    provider.start()
    try:
        stale_entry = TenantEntry(name="revoked-ns", namespace="revoked-ns", api_keys=("key-revoked",))
        # Fetched at t=900, ttl=10, max_stale=5 -> stale deadline is t=915 (< 1000).
        provider._cache["key-revoked"] = hp._CacheEntry(
            tenant=stale_entry, fetched_at=900.0, ttl=10.0
        )

        leader_entered_http = threading.Event()
        release_leader = threading.Event()
        waiter_timed_out = threading.Event()

        class _DeterministicFlight(hp._FlightEvent):
            def wait(self, timeout: Optional[float] = None) -> bool:
                # Simulate waiter exhausting timeout_seconds while leader is still in flight.
                clock.advance(timeout or 0.0)
                waiter_timed_out.set()
                return False

        monkeypatch.setattr(hp, "_FlightEvent", _DeterministicFlight)

        def _slow_iam_401(*args: Any, **kwargs: Any) -> Any:
            leader_entered_http.set()
            assert release_leader.wait(timeout=5.0)
            resp = MagicMock()
            resp.status_code = 401
            return resp

        assert provider._client is not None
        provider._client.get = MagicMock(side_effect=_slow_iam_401)

        leader_thread, leader_out = _run_lookup_thread(provider, "key-revoked")
        assert leader_entered_http.wait(timeout=5.0)

        waiter_thread, waiter_out = _run_lookup_thread(provider, "key-revoked")
        assert waiter_timed_out.wait(timeout=5.0)
        waiter_thread.join(timeout=5.0)
        assert not waiter_thread.is_alive()

        # Waiter timed out while leader is still blocked on IAM -> MUST reject, never admit stale/revoked key.
        assert "result" not in waiter_out
        assert isinstance(waiter_out.get("error"), TenantProviderUnavailable)

        # Now let leader finish with 401 -> leader returns None and evicts cache.
        release_leader.set()
        leader_thread.join(timeout=5.0)
        assert not leader_thread.is_alive()
        assert leader_out == {"result": None}
        assert "key-revoked" not in provider._cache
        assert provider._client.get.call_count == 1
    finally:
        provider.close()


@pytest.mark.parametrize("role", ["waiter", "leader"])
def test_http_provider_sim_schedule2_crosses_max_stale_during_wait_rejected(
    monkeypatch, role: str
):
    """Schedule 2: Cache starts just inside ttl + max_stale_seconds, then crosses
    max_stale_seconds while blocked in flight.wait() (waiter) or slow HTTP GET (leader) ->
    both MUST reject using post-wait monotonic time."""
    from opensandbox_server.tenants import http_provider as hp

    clock = _FakeMonotonicClock(initial=1000.0)
    monkeypatch.setattr(hp.time, "monotonic", clock)

    cfg = HTTPTenantProviderConfig(
        endpoint="http://localhost:9999/tenants",
        max_stale_seconds=5.0,
        timeout_seconds=2.0,
    )
    provider = HTTPTenantProvider(cfg)
    provider.start()
    try:
        entry = TenantEntry(name="ns-edge", namespace="ns-edge", api_keys=("key-edge",))
        # Fetched at t=986, ttl=10, max_stale=5 -> deadline is t=1001.0.
        # At t=1000.0 (lookup start), age=14.0 <= 15.0 (still inside max_stale_seconds).
        provider._cache["key-edge"] = hp._CacheEntry(
            tenant=entry, fetched_at=986.0, ttl=10.0
        )

        if role == "leader":
            def _slow_timeout(*args: Any, **kwargs: Any) -> Any:
                clock.advance(2.0)  # t=1002.0 -> age=16.0 > 15.0
                raise TimeoutError("upstream IAM read timed out")

            assert provider._client is not None
            provider._client.get = MagicMock(side_effect=_slow_timeout)
            with pytest.raises(TenantProviderUnavailable, match="stale beyond"):
                provider.lookup("key-edge")
        else:
            leader_in_http = threading.Event()
            release_leader = threading.Event()

            class _AdvancingTimeoutFlight(hp._FlightEvent):
                def wait(self, timeout: Optional[float] = None) -> bool:
                    clock.advance(timeout or 2.0)  # t=1002.0 -> age=16.0 > 15.0
                    return False

            monkeypatch.setattr(hp, "_FlightEvent", _AdvancingTimeoutFlight)

            def _blocked_iam(*args: Any, **kwargs: Any) -> Any:
                leader_in_http.set()
                assert release_leader.wait(timeout=5.0)
                raise TimeoutError("upstream IAM read timed out")

            assert provider._client is not None
            provider._client.get = MagicMock(side_effect=_blocked_iam)

            leader_thread, leader_out = _run_lookup_thread(provider, "key-edge")
            assert leader_in_http.wait(timeout=5.0)

            waiter_thread, waiter_out = _run_lookup_thread(provider, "key-edge")
            waiter_thread.join(timeout=5.0)
            assert not waiter_thread.is_alive()
            assert isinstance(waiter_out.get("error"), TenantProviderUnavailable)
            assert "stale beyond" in str(waiter_out["error"])

            release_leader.set()
            leader_thread.join(timeout=5.0)
            assert isinstance(leader_out.get("error"), TenantProviderUnavailable)
    finally:
        provider.close()


def test_http_provider_sim_schedule3_transient_slowness_within_max_stale_consistent(
    monkeypatch,
):
    """Schedule 3: Transient IAM timeout where cache remains within max_stale_seconds
    post-wait -> both leader timeout and waiter timeout consistently serve the cached
    TenantEntry per OSEP-0014, whereas a cold key with no prior valid cache raises
    TenantProviderUnavailable."""
    from opensandbox_server.tenants import http_provider as hp

    clock = _FakeMonotonicClock(initial=1000.0)
    monkeypatch.setattr(hp.time, "monotonic", clock)

    cfg = HTTPTenantProviderConfig(
        endpoint="http://localhost:9999/tenants",
        max_stale_seconds=60.0,
        timeout_seconds=2.0,
    )
    provider = HTTPTenantProvider(cfg)
    provider.start()
    try:
        valid_entry = TenantEntry(name="ns-ok", namespace="ns-ok", api_keys=("key-ok",))
        # Fetched at t=980, ttl=10, max_stale=60 -> deadline is t=1050.0.
        provider._cache["key-ok"] = hp._CacheEntry(
            tenant=valid_entry, fetched_at=980.0, ttl=10.0
        )

        leader_in_http = threading.Event()
        release_leader = threading.Event()

        class _TimeoutFlight(hp._FlightEvent):
            def wait(self, timeout: Optional[float] = None) -> bool:
                clock.advance(timeout or 2.0)  # t=1002.0 <= 1050.0
                return False

        monkeypatch.setattr(hp, "_FlightEvent", _TimeoutFlight)

        def _transient_iam_timeout(*args: Any, **kwargs: Any) -> Any:
            leader_in_http.set()
            assert release_leader.wait(timeout=5.0)
            clock.advance(1.0)  # t=1003.0 <= 1050.0
            raise TimeoutError("IAM gateway timeout")

        assert provider._client is not None
        provider._client.get = MagicMock(side_effect=_transient_iam_timeout)

        # Both waiter timeout and leader timeout serve the still-within-max_stale entry.
        leader_thread, leader_out = _run_lookup_thread(provider, "key-ok")
        assert leader_in_http.wait(timeout=5.0)

        waiter_thread, waiter_out = _run_lookup_thread(provider, "key-ok")
        waiter_thread.join(timeout=5.0)
        release_leader.set()
        leader_thread.join(timeout=5.0)

        assert waiter_out == {"result": valid_entry}
        assert leader_out == {"result": valid_entry}

        # Cold key (never validated) under the exact same waiter timeout MUST fail closed (503).
        leader_in_http.clear()
        release_leader.clear()
        cold_leader, cold_leader_out = _run_lookup_thread(provider, "never-valid-key")
        assert leader_in_http.wait(timeout=5.0)

        cold_waiter, cold_waiter_out = _run_lookup_thread(provider, "never-valid-key")
        cold_waiter.join(timeout=5.0)
        release_leader.set()
        cold_leader.join(timeout=5.0)

        assert isinstance(cold_waiter_out.get("error"), TenantProviderUnavailable)
        assert str(cold_waiter_out["error"]) == "Timed out waiting for in-flight tenant lookup"
        assert isinstance(cold_leader_out.get("error"), TenantProviderUnavailable)
    finally:
        provider.close()


def test_http_provider_sim_schedule4_leader_401_before_waiter_timeout_propagates_auth_rejection(
    monkeypatch,
):
    """Schedule 4: Leader completes with 401 before waiter timeout -> waiter receives
    auth rejection (None), never stale cache, even when stale cache was within max_stale_seconds."""
    from opensandbox_server.tenants import http_provider as hp

    clock = _FakeMonotonicClock(initial=1000.0)
    monkeypatch.setattr(hp.time, "monotonic", clock)

    cfg = HTTPTenantProviderConfig(
        endpoint="http://localhost:9999/tenants",
        max_stale_seconds=300.0,
        timeout_seconds=5.0,
    )
    provider = HTTPTenantProvider(cfg)
    provider.start()
    try:
        cached_entry = TenantEntry(name="ns-rev", namespace="ns-rev", api_keys=("key-401",))
        # Within max_stale_seconds (age=20, ttl=10, max_stale=300), so ONLY an explicit 401 rejects it.
        provider._cache["key-401"] = hp._CacheEntry(
            tenant=cached_entry, fetched_at=980.0, ttl=10.0
        )

        leader_in_http = threading.Event()
        waiter_waiting = threading.Event()
        release_leader = threading.Event()

        class _InstrumentedFlight(hp._FlightEvent):
            def wait(self, timeout: Optional[float] = None) -> bool:
                waiter_waiting.set()
                return super().wait(timeout=timeout)

        monkeypatch.setattr(hp, "_FlightEvent", _InstrumentedFlight)

        def _iam_401(*args: Any, **kwargs: Any) -> Any:
            leader_in_http.set()
            assert release_leader.wait(timeout=5.0)
            clock.advance(0.5)
            resp = MagicMock()
            resp.status_code = 401
            return resp

        assert provider._client is not None
        provider._client.get = MagicMock(side_effect=_iam_401)

        leader_thread, leader_out = _run_lookup_thread(provider, "key-401")
        assert leader_in_http.wait(timeout=5.0)

        waiter_thread, waiter_out = _run_lookup_thread(provider, "key-401")
        assert waiter_waiting.wait(timeout=5.0)

        release_leader.set()
        leader_thread.join(timeout=5.0)
        waiter_thread.join(timeout=5.0)

        assert leader_out == {"result": None}
        assert waiter_out == {"result": None}
        assert "key-401" not in provider._cache
        assert provider._client.get.call_count == 1
    finally:
        provider.close()


@pytest.mark.parametrize("cache_state", ["cold", "expired"])
def test_http_provider_sim_schedule5_twenty_concurrent_threads_single_upstream_request(
    monkeypatch, cache_state: str
):
    """Schedule 5: 20 concurrent threads hitting a cold or expired key send
    exactly 1 upstream HTTP request during the flight and all receive the refreshed TenantEntry."""
    from opensandbox_server.tenants import http_provider as hp

    clock = _FakeMonotonicClock(initial=1000.0)
    monkeypatch.setattr(hp.time, "monotonic", clock)

    cfg = HTTPTenantProviderConfig(
        endpoint="http://localhost:9999/tenants",
        max_stale_seconds=30.0,
        timeout_seconds=5.0,
    )
    provider = HTTPTenantProvider(cfg)
    provider.start()
    try:
        if cache_state == "expired":
            old_entry = TenantEntry(name="ns-old", namespace="ns-old", api_keys=("key-20",))
            provider._cache["key-20"] = hp._CacheEntry(
                tenant=old_entry, fetched_at=900.0, ttl=10.0
            )

        num_threads = 20
        start_barrier = threading.Barrier(num_threads)
        leader_in_http = threading.Event()
        all_waiters_parked = threading.Event()
        waiter_count_lock = threading.Lock()
        parked_waiters = 0

        class _CountingFlight(hp._FlightEvent):
            def wait(self, timeout: Optional[float] = None) -> bool:
                nonlocal parked_waiters
                with waiter_count_lock:
                    parked_waiters += 1
                    if parked_waiters == num_threads - 1:
                        all_waiters_parked.set()
                return super().wait(timeout=timeout)

        monkeypatch.setattr(hp, "_FlightEvent", _CountingFlight)

        def _single_upstream_200(*args: Any, **kwargs: Any) -> Any:
            leader_in_http.set()
            assert all_waiters_parked.wait(timeout=5.0)
            clock.advance(0.2)
            resp = MagicMock()
            resp.status_code = 200
            resp.json.return_value = {"namespace": "ns-fresh-20", "ttl": 60}
            resp.raise_for_status = MagicMock()
            return resp

        assert provider._client is not None
        provider._client.get = MagicMock(side_effect=_single_upstream_200)

        results: List[Optional[TenantEntry]] = [None] * num_threads
        errors: List[BaseException] = []
        errors_lock = threading.Lock()

        def _worker(idx: int) -> None:
            try:
                start_barrier.wait(timeout=5.0)
                results[idx] = provider.lookup("key-20")
            except BaseException as exc:  # noqa: BLE001
                with errors_lock:
                    errors.append(exc)

        threads = [
            threading.Thread(target=_worker, args=(i,), daemon=True)
            for i in range(num_threads)
        ]
        for t in threads:
            t.start()
        for t in threads:
            t.join(timeout=5.0)
            assert not t.is_alive()

        assert errors == []
        assert provider._client.get.call_count == 1
        assert all(r is not None and r.namespace == "ns-fresh-20" for r in results)

        # Follow-up lookup within refreshed TTL hits cache without another HTTP call.
        clock.advance(10.0)
        cached_hit = provider.lookup("key-20")
        assert cached_hit is not None and cached_hit.namespace == "ns-fresh-20"
        assert provider._client.get.call_count == 1
    finally:
        provider.close()


def test_http_provider_sim_leader_base_exception_aborts_cleanly_for_waiter(monkeypatch):
    """If the leader thread aborts with a BaseException (e.g., cancellation/interrupt),
    inflight state is cleaned up and waiting threads fail closed with TenantProviderUnavailable."""
    from opensandbox_server.tenants import http_provider as hp

    class _SimulatedAbort(BaseException):
        pass

    cfg = HTTPTenantProviderConfig(
        endpoint="http://localhost:9999/tenants",
        max_stale_seconds=0.0,
        timeout_seconds=5.0,
    )
    provider = HTTPTenantProvider(cfg)
    provider.start()
    try:
        leader_in_http = threading.Event()
        waiter_waiting = threading.Event()

        class _InstrumentedFlight(hp._FlightEvent):
            def wait(self, timeout: Optional[float] = None) -> bool:
                waiter_waiting.set()
                return super().wait(timeout=timeout)

        monkeypatch.setattr(hp, "_FlightEvent", _InstrumentedFlight)

        def _aborting_get(*args: Any, **kwargs: Any) -> Any:
            leader_in_http.set()
            assert waiter_waiting.wait(timeout=5.0)
            raise _SimulatedAbort("leader aborted")

        assert provider._client is not None
        provider._client.get = MagicMock(side_effect=_aborting_get)

        leader_thread, leader_out = _run_lookup_thread(provider, "key-abort")
        assert leader_in_http.wait(timeout=5.0)

        waiter_thread, waiter_out = _run_lookup_thread(provider, "key-abort")
        leader_thread.join(timeout=5.0)
        waiter_thread.join(timeout=5.0)

        assert isinstance(leader_out.get("error"), _SimulatedAbort)
        assert isinstance(waiter_out.get("error"), TenantProviderUnavailable)
        assert "key-abort" not in provider._inflight
    finally:
        provider.close()


def test_http_provider_sim_double_checked_cache_and_concurrent_refresh_edges(monkeypatch):
    """Cover remaining race edges:
    1) Straggler arriving at _fetch_and_cache right after leader refreshed cache uses
       double-checked locking without firing a 2nd upstream HTTP request.
    2) Waiter timing out right before leader commits a fresh 200 entry returns the
       fresh entry without logging a false stale-cache warning.
    3) Empty namespace from upstream endpoint fails closed as TenantProviderUnavailable.
    """
    from opensandbox_server.tenants import http_provider as hp

    clock = _FakeMonotonicClock(initial=1000.0)
    monkeypatch.setattr(hp.time, "monotonic", clock)

    cfg = HTTPTenantProviderConfig(
        endpoint="https://iam.internal/tenants",
        max_stale_seconds=0.0,
        timeout_seconds=1.0,
    )
    provider = HTTPTenantProvider(cfg)
    callbacks = []
    provider.on_reload(lambda entries: callbacks.append(entries))
    assert len(provider._callbacks) == 1
    provider.start()
    try:
        # 1) Direct double-checked locking inside _fetch_and_cache when cache was just populated.
        fresh_entry = TenantEntry(name="ns-dcl", namespace="ns-dcl", api_keys=("key-dcl",))
        provider._cache["key-dcl"] = hp._CacheEntry(
            tenant=fresh_entry, fetched_at=995.0, ttl=30.0
        )
        assert provider._client is not None
        provider._client.get = MagicMock(side_effect=AssertionError("must not call HTTP"))
        assert provider._fetch_and_cache("key-dcl") is fresh_entry

        # 2) Waiter times out, and right before _serve_stale_or_raise checks _cache,
        #    leader populates a fresh entry (even with max_stale_seconds=0).
        refreshed_entry = TenantEntry(name="ns-race", namespace="ns-race", api_keys=("key-race",))
        leader_in_http = threading.Event()
        waiter_timed_out = threading.Event()
        leader_committed = threading.Event()

        class _RaceFlight(hp._FlightEvent):
            def wait(self, timeout: Optional[float] = None) -> bool:
                return False

        orig_serve = provider._serve_stale_or_raise

        def _delayed_serve(api_key: str, cause: Exception) -> TenantEntry:
            waiter_timed_out.set()
            assert leader_committed.wait(timeout=5.0)
            return orig_serve(api_key, cause)

        monkeypatch.setattr(hp, "_FlightEvent", _RaceFlight)
        monkeypatch.setattr(provider, "_serve_stale_or_raise", _delayed_serve)

        def _leader_200(*args: Any, **kwargs: Any) -> Any:
            leader_in_http.set()
            assert waiter_timed_out.wait(timeout=5.0)
            resp = MagicMock()
            resp.status_code = 200
            resp.json.return_value = {"namespace": "ns-race", "ttl": 60}
            resp.raise_for_status = MagicMock()
            return resp

        provider._client.get = MagicMock(side_effect=_leader_200)
        leader_t, leader_out = _run_lookup_thread(provider, "key-race")
        assert leader_in_http.wait(timeout=5.0)
        waiter_t, waiter_out = _run_lookup_thread(provider, "key-race")
        leader_t.join(timeout=5.0)
        leader_committed.set()
        waiter_t.join(timeout=5.0)
        assert leader_out == {"result": refreshed_entry}
        assert waiter_out == {"result": refreshed_entry}

        # 3) Empty namespace from upstream endpoint fails closed (503).
        monkeypatch.setattr(provider, "_serve_stale_or_raise", orig_serve)
        bad_resp = MagicMock()
        bad_resp.status_code = 200
        bad_resp.json.return_value = {"namespace": "   ", "ttl": 60}
        bad_resp.raise_for_status = MagicMock()
        provider._client.get = MagicMock(return_value=bad_resp)
        with pytest.raises(TenantProviderUnavailable, match="empty namespace"):
            provider.lookup("key-empty-ns")
    finally:
        provider.close()
