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
from typing import Any, Callable, List, Union
from unittest.mock import MagicMock

import pytest
from kubernetes.client import (
    ApiException,
    V1ConfigMap,
    V1ConfigMapList,
    V1ListMeta,
    V1Namespace,
    V1NamespaceList,
    V1ObjectMeta,
)

from opensandbox_server.config import TenantsConfig
from opensandbox_server.tenants import validate_tenant_namespaces_on_startup
from opensandbox_server.tenants.configmap_provider import (
    TENANT_KEYS_LABEL_SELECTOR,
    ConfigMapTenantProvider,
    hash_api_key,
)
from opensandbox_server.tenants.provider import TenantProviderUnavailable


def _cm(
    namespace: str,
    data: dict[str, str],
    name: str = "opensandbox-tenant",
    resource_version: str | None = None,
) -> V1ConfigMap:
    return V1ConfigMap(
        metadata=V1ObjectMeta(name=name, namespace=namespace, resource_version=resource_version),
        data=data,
    )


def _cm_list(*config_maps: V1ConfigMap, resource_version: str = "1") -> V1ConfigMapList:
    return V1ConfigMapList(
        metadata=V1ListMeta(resource_version=resource_version), items=list(config_maps)
    )


def _ns_list(*names: str) -> V1NamespaceList:
    return V1NamespaceList(items=[V1Namespace(metadata=V1ObjectMeta(name=n)) for n in names])


def _api(*config_maps: V1ConfigMap, enabled_namespaces: tuple[str, ...] = ("ns-alpha", "ns-beta")) -> MagicMock:
    api = MagicMock()
    api.list_config_map_for_all_namespaces.return_value = _cm_list(*config_maps)
    api.list_namespace.return_value = _ns_list(*enabled_namespaces)
    return api


def _namespace(provider: ConfigMapTenantProvider, api_key: str) -> str | None:
    entry = provider.lookup(api_key)
    return entry.namespace if entry else None


def _provider(api: MagicMock, **kwargs) -> ConfigMapTenantProvider:
    # Tests drive LIST and WATCH directly instead of running the background thread.
    provider = ConfigMapTenantProvider(lambda: api, **kwargs)
    provider._core_v1_api = api
    provider._list()
    return provider


_StreamOutcome = Union[List[dict], Exception, Callable[[], List[dict]]]


class _FakeWatch:
    """Stands in for ``kubernetes.watch.Watch``; each ``stream()`` call consumes one scripted outcome."""

    def __init__(self, script: List[_StreamOutcome], default: _StreamOutcome | None = None) -> None:
        self.script = script
        self.default: _StreamOutcome = default if default is not None else []
        self.calls: List[dict[str, Any]] = []

    def __call__(self) -> "_FakeWatch":
        return self

    def stream(self, func, **kwargs):
        self.calls.append(kwargs)
        outcome = self.script.pop(0) if self.script else self.default
        if isinstance(outcome, Exception):
            raise outcome
        if callable(outcome):
            outcome = outcome()
        return iter(outcome)

    def stop(self) -> None:
        pass


def _fake_watch(monkeypatch, script: List[_StreamOutcome]) -> _FakeWatch:
    fake = _FakeWatch(script)
    monkeypatch.setattr("opensandbox_server.tenants.configmap_provider.watch.Watch", fake)
    return fake


def _event(event_type: str, cm: V1ConfigMap) -> dict:
    return {"type": event_type, "object": cm}


def test_tenants_config_accepts_configmap_provider():
    assert TenantsConfig(provider="configmap").provider == "configmap"


def test_tenants_config_rejects_zero_max_stale_for_configmap():
    for value in (0, 1.5):
        with pytest.raises(ValueError, match="max_stale_seconds must be at least 2"):
            TenantsConfig(provider="configmap", max_stale_seconds=value)
    assert TenantsConfig(provider="configmap", max_stale_seconds=2).max_stale_seconds == 2
    assert TenantsConfig(provider="http", endpoint="https://x", max_stale_seconds=0).max_stale_seconds == 0


def test_lookup_resolves_namespace_of_configmap_holding_key_hash():
    api = _api(
        _cm("ns-alpha", {"current": hash_api_key("ns-alpha.key-alpha")}),
        _cm("ns-beta", {"current": hash_api_key("ns-beta.key-beta")}),
    )
    provider = _provider(api)
    try:
        assert (
            api.list_config_map_for_all_namespaces.call_args.kwargs["label_selector"]
            == TENANT_KEYS_LABEL_SELECTOR
        )
        alpha = provider.lookup("ns-alpha.key-alpha")
        assert alpha is not None
        assert (alpha.name, alpha.namespace) == ("ns-alpha", "ns-alpha")
        beta = provider.lookup("ns-beta.key-beta")
        assert beta is not None
        assert beta.namespace == "ns-beta"
        assert provider.lookup("unknown") is None
        # The raw key must not be accepted as if it were a stored digest.
        assert provider.lookup(hash_api_key("ns-alpha.key-alpha")) is None
    finally:
        provider.close()


def test_multiple_keys_per_namespace_support_rotation():
    api = _api(
        _cm("ns-alpha", {"old": hash_api_key("ns-alpha.old-key"), "new": hash_api_key("ns-alpha.new-key")}),
    )
    provider = _provider(api)
    try:
        assert _namespace(provider, "ns-alpha.old-key") == "ns-alpha"
        assert _namespace(provider, "ns-alpha.new-key") == "ns-alpha"
        assert [e.namespace for e in provider.list_tenants()] == ["ns-alpha"]
    finally:
        provider.close()


def test_invalid_digest_values_are_skipped():
    api = _api(
        _cm(
            "ns-alpha",
            {
                "plaintext": "ns-alpha.key-alpha",
                "upper": hash_api_key("ns-alpha.key-upper").upper(),
                "ok": hash_api_key("ns-alpha.key-ok"),
            },
        ),
    )
    provider = _provider(api)
    try:
        assert provider.lookup("ns-alpha.key-alpha") is None
        assert provider.lookup("ns-alpha.key-upper") is None
        assert _namespace(provider, "ns-alpha.key-ok") == "ns-alpha"
    finally:
        provider.close()


def test_copied_digest_does_not_affect_owning_tenant():
    # Anyone who can read ConfigMaps sees the digest; registering it in another
    # namespace must neither revoke the owner's key nor grant it elsewhere.
    digest = hash_api_key("ns-alpha.key-alpha")
    api = _api(
        _cm("ns-alpha", {"k": digest}),
        _cm("ns-beta", {"copied": digest}),
    )
    provider = _provider(api)
    try:
        assert _namespace(provider, "ns-alpha.key-alpha") == "ns-alpha"
        assert provider.lookup("ns-beta.key-alpha") is None
    finally:
        provider.close()


def test_key_must_carry_its_tenant_namespace():
    api = _api(
        _cm("ns-alpha", {"bare": hash_api_key("key-alpha"), "dot": hash_api_key(".key-alpha")}),
    )
    provider = _provider(api)
    try:
        assert provider.lookup("key-alpha") is None
        assert provider.lookup(".key-alpha") is None
        assert provider.lookup("ns-beta.key-alpha") is None
    finally:
        provider.close()


def test_relist_replaces_state_and_notifies_only_on_change():
    api = _api(_cm("ns-alpha", {"k": hash_api_key("ns-alpha.key-alpha")}))
    provider = _provider(api)
    reloads = []
    provider.on_reload(lambda entries: reloads.append([e.namespace for e in entries]))
    try:
        api.list_config_map_for_all_namespaces.return_value = _cm_list(
            _cm("ns-beta", {"k": hash_api_key("ns-beta.key-beta")}), resource_version="7"
        )
        provider._list()
        assert provider.lookup("ns-alpha.key-alpha") is None
        assert _namespace(provider, "ns-beta.key-beta") == "ns-beta"
        assert provider._resource_version == "7"
        assert reloads == [["ns-beta"]]

        provider._list()
        assert reloads == [["ns-beta"]]
    finally:
        provider.close()


def test_watch_events_add_modify_and_revoke_keys(monkeypatch):
    api = _api(_cm("ns-alpha", {"k": hash_api_key("ns-alpha.key-alpha")}))
    provider = _provider(api, max_stale_seconds=60)
    reloads = []
    provider.on_reload(lambda entries: reloads.append([e.namespace for e in entries]))
    fake = _fake_watch(
        monkeypatch,
        [
            [
                _event("ADDED", _cm("ns-beta", {"k": hash_api_key("ns-beta.key-beta")}, resource_version="2")),
                _event("MODIFIED", _cm("ns-alpha", {"k": hash_api_key("ns-alpha.key-alpha-2")}, resource_version="3")),
            ],
            [_event("DELETED", _cm("ns-beta", {}, resource_version="4"))],
        ],
    )
    try:
        provider._watch_once()
        assert fake.calls[0]["label_selector"] == TENANT_KEYS_LABEL_SELECTOR
        assert fake.calls[0]["resource_version"] == "1"
        # The stream must end well inside max_stale_seconds so a quiet watch stays fresh.
        assert fake.calls[0]["timeout_seconds"] == 30
        assert _namespace(provider, "ns-beta.key-beta") == "ns-beta"
        assert provider.lookup("ns-alpha.key-alpha") is None
        assert _namespace(provider, "ns-alpha.key-alpha-2") == "ns-alpha"

        provider._watch_once()
        assert fake.calls[1]["resource_version"] == "3"
        assert provider.lookup("ns-beta.key-beta") is None
        # ADDED and MODIFIED each change the tenant entries; DELETED removes ns-beta.
        assert reloads == [["ns-alpha", "ns-beta"], ["ns-alpha", "ns-beta"], ["ns-alpha"]]
        api.list_config_map_for_all_namespaces.assert_called_once()
    finally:
        provider.close()


def test_same_name_configmaps_in_different_namespaces_are_tracked_separately(monkeypatch):
    api = _api(
        _cm("ns-alpha", {"k": hash_api_key("ns-alpha.key-alpha")}),
        _cm("ns-beta", {"k": hash_api_key("ns-beta.key-beta")}),
    )
    provider = _provider(api)
    _fake_watch(monkeypatch, [[_event("DELETED", _cm("ns-beta", {}, resource_version="2"))]])
    try:
        provider._watch_once()
        assert provider.lookup("ns-beta.key-beta") is None
        assert _namespace(provider, "ns-alpha.key-alpha") == "ns-alpha"
    finally:
        provider.close()


def test_run_relists_after_watch_cursor_expires(monkeypatch):
    api = _api(_cm("ns-alpha", {"k": hash_api_key("ns-alpha.key-alpha")}))
    provider = _provider(api)

    def _stop_after_resumed_watch() -> List[dict]:
        provider._stop.set()
        return []

    api.list_config_map_for_all_namespaces.return_value = _cm_list(
        _cm("ns-beta", {"k": hash_api_key("ns-beta.key-beta")}), resource_version="9"
    )
    fake = _fake_watch(monkeypatch, [ApiException(status=410), _stop_after_resumed_watch])
    waits = []
    monkeypatch.setattr(provider, "_wait_before_retry", lambda backoff: waits.append(backoff) or backoff)

    provider._run()

    assert api.list_config_map_for_all_namespaces.call_count == 2
    assert fake.calls[1]["resource_version"] == "9"
    assert waits == []
    assert _namespace(provider, "ns-beta.key-beta") == "ns-beta"


def test_run_backs_off_and_relists_after_watch_error(monkeypatch):
    api = _api(_cm("ns-alpha", {"k": hash_api_key("ns-alpha.key-alpha")}))
    provider = _provider(api)

    def _stop_after_resumed_watch() -> List[dict]:
        provider._stop.set()
        return []

    _fake_watch(monkeypatch, [ApiException(status=500), _stop_after_resumed_watch])
    waits = []
    monkeypatch.setattr(provider, "_wait_before_retry", lambda backoff: waits.append(backoff) or backoff)

    provider._run()

    assert waits == [1.0]
    assert api.list_config_map_for_all_namespaces.call_count == 2


def test_backoff_keeps_growing_when_list_succeeds_but_watch_keeps_failing(monkeypatch):
    api = _api(_cm("ns-alpha", {"k": hash_api_key("ns-alpha.key-alpha")}))
    provider = _provider(api)

    def _stop_after_resumed_watch() -> List[dict]:
        provider._stop.set()
        return []

    _fake_watch(
        monkeypatch,
        [ApiException(status=403), ApiException(status=403), ApiException(status=403), _stop_after_resumed_watch],
    )
    waits = []
    monkeypatch.setattr(
        provider, "_wait_before_retry", lambda backoff: waits.append(backoff) or min(backoff * 2, 10.0)
    )

    provider._run()

    # Each failed WATCH is followed by a successful LIST; that LIST must not reset the backoff.
    assert waits == [1.0, 2.0, 4.0]


def test_list_uses_bounded_request_timeout():
    api = _api(_cm("ns-alpha", {"k": hash_api_key("ns-alpha.key-alpha")}))
    provider = _provider(api)
    try:
        connect, read = api.list_config_map_for_all_namespaces.call_args.kwargs["_request_timeout"]
        assert connect > 0 and read > 0
    finally:
        provider.close()


def test_event_and_relist_publish_state_in_one_critical_section():
    api = _api(_cm("ns-alpha", {"k": hash_api_key("ns-alpha.key-alpha")}))
    provider = _provider(api)

    class _CountingLock:
        def __init__(self) -> None:
            self.inner = threading.Lock()
            self.acquired = 0

        def __enter__(self):
            self.inner.acquire()
            self.acquired += 1
            return self

        def __exit__(self, *exc) -> None:
            self.inner.release()

    lock = _CountingLock()
    provider._lock = lock  # type: ignore[assignment]
    try:
        # Releasing the lock between the state update and the lookup swap would let a
        # concurrent lookup authenticate a key the event just revoked.
        provider._apply_event(_event("DELETED", _cm("ns-alpha", {}, resource_version="2")))
        assert lock.acquired == 1
        assert provider.lookup("ns-alpha.key-alpha") is None

        lock.acquired = 0
        provider._list()
        assert lock.acquired == 1
    finally:
        provider.close()


def test_configmaps_only_count_in_labeled_namespaces():
    api = _api(
        _cm("ns-alpha", {"k": hash_api_key("ns-alpha.key-alpha")}),
        _cm("ns-rogue", {"k": hash_api_key("ns-rogue.key-rogue")}),
        enabled_namespaces=("ns-alpha",),
    )
    provider = _provider(api)
    try:
        assert api.list_namespace.call_args.kwargs["label_selector"] == TENANT_KEYS_LABEL_SELECTOR
        assert _namespace(provider, "ns-alpha.key-alpha") == "ns-alpha"
        # A namespace-local writer cannot self-register a tenant without the cluster-scoped label.
        assert provider.lookup("ns-rogue.key-rogue") is None
        assert [e.namespace for e in provider.list_tenants()] == ["ns-alpha"]
    finally:
        provider.close()


def test_configmap_event_in_newly_labeled_namespace_refreshes_namespaces(monkeypatch):
    api = _api(enabled_namespaces=())
    provider = _provider(api)
    api.list_namespace.return_value = _ns_list("ns-alpha")
    _fake_watch(
        monkeypatch,
        [[_event("ADDED", _cm("ns-alpha", {"k": hash_api_key("ns-alpha.key-alpha")}, resource_version="2"))]],
    )
    try:
        provider._watch_once()
        assert _namespace(provider, "ns-alpha.key-alpha") == "ns-alpha"
    finally:
        provider.close()


def test_removing_namespace_label_revokes_keys_on_next_watch_cycle(monkeypatch):
    api = _api(_cm("ns-alpha", {"k": hash_api_key("ns-alpha.key-alpha")}))
    provider = _provider(api)
    reloads = []
    provider.on_reload(lambda entries: reloads.append([e.namespace for e in entries]))
    _fake_watch(monkeypatch, [[]])
    try:
        assert _namespace(provider, "ns-alpha.key-alpha") == "ns-alpha"
        api.list_namespace.return_value = _ns_list()
        assert provider._run_cycle() is True
        assert provider.lookup("ns-alpha.key-alpha") is None
        assert reloads == [[]]
    finally:
        provider.close()


def test_start_runs_watch_in_background_until_close(monkeypatch):
    api = _api(_cm("ns-alpha", {"k": hash_api_key("ns-alpha.key-alpha")}))
    provider = ConfigMapTenantProvider(lambda: api)

    def _idle_stream() -> List[dict]:
        provider._stop.wait(0.01)
        return []

    fake = _FakeWatch([], default=_idle_stream)
    monkeypatch.setattr("opensandbox_server.tenants.configmap_provider.watch.Watch", fake)

    provider.start()
    try:
        assert provider.ready()
        assert _namespace(provider, "ns-alpha.key-alpha") == "ns-alpha"
    finally:
        provider.close()
    assert provider._thread is not None
    assert not provider._thread.is_alive()


def test_start_fails_when_initial_list_fails():
    api = MagicMock()
    api.list_config_map_for_all_namespaces.side_effect = RuntimeError("forbidden")
    provider = ConfigMapTenantProvider(lambda: api)
    with pytest.raises(RuntimeError):
        provider.start()
    assert not provider.ready()


def test_lookup_fails_closed_after_max_stale_and_recovers_on_watch(monkeypatch):
    api = _api(_cm("ns-alpha", {"k": hash_api_key("ns-alpha.key-alpha")}))
    provider = _provider(api, max_stale_seconds=60)
    _fake_watch(monkeypatch, [[]])
    try:
        synced_at = provider._last_contact_at
        assert synced_at is not None
        monkeypatch.setattr(
            "opensandbox_server.tenants.configmap_provider.time.monotonic",
            lambda: synced_at + 30,
        )
        assert _namespace(provider, "ns-alpha.key-alpha") == "ns-alpha"

        monkeypatch.setattr(
            "opensandbox_server.tenants.configmap_provider.time.monotonic",
            lambda: synced_at + 61,
        )
        with pytest.raises(TenantProviderUnavailable):
            provider.lookup("ns-alpha.key-alpha")

        # A watch stream that ends at its server-side timeout confirms the view again.
        provider._watch_once()
        assert _namespace(provider, "ns-alpha.key-alpha") == "ns-alpha"
    finally:
        provider.close()


def test_startup_validation_checks_configmap_tenant_namespaces():
    api = _api(
        _cm("ns-alpha", {"k": hash_api_key("ns-alpha.key-alpha")}),
        _cm("ns-beta", {"k": hash_api_key("ns-beta.key-beta")}),
    )
    provider = _provider(api)
    try:
        assert provider.supports_enumeration
        core_v1 = MagicMock()
        validate_tenant_namespaces_on_startup(provider, core_v1)
        assert core_v1.read_namespace.call_count == 2
    finally:
        provider.close()


def test_retry_backoff_is_capped_so_recovery_is_noticed_quickly():
    provider = ConfigMapTenantProvider(MagicMock)
    provider._stop.set()
    backoff = 1.0
    for _ in range(10):
        backoff = provider._wait_before_retry(backoff)
    assert backoff == 10.0


@pytest.mark.asyncio
async def test_lifespan_exits_cleanly_when_tenant_provider_cannot_start(monkeypatch):
    from fastapi import FastAPI

    import opensandbox_server.main as main_module

    class _ExitCalled(Exception):
        pass

    def _exit(code: int) -> None:
        raise _ExitCalled(code)

    failing = MagicMock()
    failing.start.side_effect = RuntimeError("connection refused")
    monkeypatch.setattr(main_module, "tenant_provider", failing)
    monkeypatch.setattr(main_module.os, "_exit", _exit)
    logger = MagicMock()
    monkeypatch.setattr(main_module, "logger", logger)

    with pytest.raises(_ExitCalled) as exc_info:
        async with main_module.lifespan(FastAPI()):
            pass
    assert exc_info.value.args == (1,)
    logger.error.assert_called_once_with("Tenant provider startup failed: connection refused")
