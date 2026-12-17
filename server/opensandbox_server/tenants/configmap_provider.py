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

"""TenantProvider backed by labeled ConfigMaps in tenant namespaces.

Each ConfigMap labeled ``opensandbox.io/tenant-keys=true`` registers the
SHA-256 hex digests in its ``data`` values as API keys of the tenant whose
namespace holds the ConfigMap. Only digests are stored, so ConfigMap read
access never exposes a usable key.

API keys take the form ``<namespace>.<secret>``. A lookup consults only the
digests registered in the key's own namespace, so copying a digest into
another namespace neither grants nor revokes anything.

ConfigMaps only count in namespaces that carry the same label. Namespaces are
cluster-scoped, so a principal with write access inside a namespace cannot
turn that namespace into a tenant; a cluster administrator opts it in.

The provider keeps the labeled ConfigMaps in memory with LIST + WATCH, so key
additions and revocations apply as soon as the API server reports them. The
labeled namespaces are re-listed before every watch stream, so removing the
namespace label revokes its keys within one watch timeout.
"""

from __future__ import annotations

import hashlib
import logging
import re
import threading
import time
from typing import Callable, Dict, List, Optional, Set, Tuple

from kubernetes import watch
from kubernetes.client import ApiException, CoreV1Api, V1ConfigMap

from opensandbox_server.tenants.models import TenantEntry
from opensandbox_server.tenants.provider import TenantProviderUnavailable

logger = logging.getLogger(__name__)

TENANT_KEYS_LABEL = "opensandbox.io/tenant-keys"
TENANT_KEYS_LABEL_SELECTOR = f"{TENANT_KEYS_LABEL}=true"
WATCH_TIMEOUT_SECONDS = 60
RESYNC_PERIOD_SECONDS = 300.0

_WATCH_CONNECT_TIMEOUT_SECONDS = 10
_WATCH_READ_TIMEOUT_BUFFER_SECONDS = 10
_LIST_READ_TIMEOUT_SECONDS = 60
_MAX_BACKOFF_SECONDS = 10.0
_SHA256_HEX = re.compile(r"^[0-9a-f]{64}$")

# (namespace, name) -> ConfigMap data
_ConfigMapKey = Tuple[str, str]
# (namespace, digest) -> tenant
_LookupKey = Tuple[str, str]


def hash_api_key(api_key: str) -> str:
    return hashlib.sha256(api_key.encode("utf-8")).hexdigest()


def _build_lookup(
    config_maps: Dict[_ConfigMapKey, Dict[str, str]], enabled_namespaces: Set[str]
) -> Dict[_LookupKey, TenantEntry]:
    digests_by_namespace: Dict[str, Set[str]] = {}
    for (namespace, name), data in config_maps.items():
        if namespace not in enabled_namespaces:
            continue
        for data_key, value in data.items():
            digest = (value or "").strip()
            if not _SHA256_HEX.match(digest):
                logger.warning(
                    f"Skipping tenant key '{data_key}' in ConfigMap "
                    f"{namespace}/{name}: value must be a lowercase SHA-256 hex digest"
                )
                continue
            digests_by_namespace.setdefault(namespace, set()).add(digest)

    lookup: Dict[_LookupKey, TenantEntry] = {}
    for namespace, digests in digests_by_namespace.items():
        entry = TenantEntry(name=namespace, namespace=namespace, api_keys=tuple(sorted(digests)))
        for digest in digests:
            lookup[(namespace, digest)] = entry
    return lookup


def _key_and_data(cm: V1ConfigMap) -> Optional[Tuple[_ConfigMapKey, Dict[str, str]]]:
    metadata = cm.metadata
    if metadata is None or not metadata.namespace or not metadata.name:
        return None
    return (metadata.namespace, metadata.name), dict(cm.data or {})


class ConfigMapTenantProvider:
    """TenantProvider that watches labeled ConfigMaps across all namespaces."""

    def __init__(
        self,
        core_v1_api_factory: Callable[[], CoreV1Api],
        max_stale_seconds: float = 300.0,
        watch_timeout_seconds: int = WATCH_TIMEOUT_SECONDS,
        resync_period_seconds: float = RESYNC_PERIOD_SECONDS,
    ) -> None:
        self._core_v1_api_factory = core_v1_api_factory
        self._core_v1_api: Optional[CoreV1Api] = None
        self._max_stale_seconds = max_stale_seconds
        # A quiet but healthy watch only refreshes freshness when its stream
        # ends, so each stream must end well inside the staleness window.
        self._watch_timeout_seconds = max(1, min(watch_timeout_seconds, int(max_stale_seconds // 2)))
        self._resync_period_seconds = resync_period_seconds
        self._lock = threading.Lock()
        self._config_maps: Dict[_ConfigMapKey, Dict[str, str]] = {}
        self._enabled_namespaces: Set[str] = set()
        self._lookup: Dict[_LookupKey, TenantEntry] = {}
        self._resource_version: Optional[str] = None
        self._needs_list = True
        self._last_list_at: Optional[float] = None
        # Last time the API server confirmed this view is current: a LIST, a
        # WATCH event, or a WATCH stream that ended at its server-side timeout.
        self._last_contact_at: Optional[float] = None
        self._callbacks: List[Callable[[List[TenantEntry]], None]] = []
        self._stop = threading.Event()
        self._thread: Optional[threading.Thread] = None
        self._active_watch: Optional[watch.Watch] = None

    @property
    def supports_enumeration(self) -> bool:
        return True

    def lookup(self, api_key: str) -> Optional[TenantEntry]:
        with self._lock:
            last_contact_at = self._last_contact_at
            if last_contact_at is None:
                raise TenantProviderUnavailable("ConfigMap tenant provider has not synced")
            if time.monotonic() - last_contact_at > self._max_stale_seconds:
                raise TenantProviderUnavailable(
                    f"ConfigMap tenant watch not confirmed for more than {self._max_stale_seconds}s"
                )
            namespace, sep, _ = api_key.partition(".")
            if not sep or not namespace:
                return None
            return self._lookup.get((namespace, hash_api_key(api_key)))

    def list_tenants(self) -> List[TenantEntry]:
        with self._lock:
            return _unique_entries(self._lookup)

    def ready(self) -> bool:
        with self._lock:
            return self._last_contact_at is not None

    def start(self) -> None:
        self._core_v1_api = self._core_v1_api_factory()
        self._list()
        self._thread = threading.Thread(
            target=self._run, daemon=True, name="tenant-configmap-watcher"
        )
        self._thread.start()

    def close(self) -> None:
        self._stop.set()
        with self._lock:
            active_watch = self._active_watch
        if active_watch is not None:
            try:
                active_watch.stop()
            except Exception:
                pass
        if self._thread and self._thread.is_alive():
            self._thread.join(timeout=5)

    def on_reload(self, callback: Callable[[List[TenantEntry]], None]) -> None:
        self._callbacks.append(callback)

    def _run(self) -> None:
        backoff = 1.0
        while not self._stop.is_set():
            try:
                if self._run_cycle():
                    # Only a completed WATCH proves the stream is healthy; a LIST
                    # alone must not reset the backoff of a failing watch.
                    backoff = 1.0
            except ApiException as exc:
                self._needs_list = True
                if exc.status == 410:
                    # The watch cursor expired; a fresh LIST restores it.
                    continue
                logger.warning(f"Tenant ConfigMap watch failed: {exc}")
                backoff = self._wait_before_retry(backoff)
            except Exception:
                logger.exception("Tenant ConfigMap watch failed — keeping previous state")
                self._needs_list = True
                backoff = self._wait_before_retry(backoff)

    def _run_cycle(self) -> bool:
        """Run one LIST or WATCH; return True when a WATCH completed."""
        last_list_at = self._last_list_at
        if (
            self._needs_list
            or last_list_at is None
            or time.monotonic() - last_list_at >= self._resync_period_seconds
        ):
            self._list()
            return False
        self._refresh_namespaces()
        self._watch_once()
        return True

    def _wait_before_retry(self, backoff: float) -> float:
        self._stop.wait(backoff)
        return min(backoff * 2, _MAX_BACKOFF_SECONDS)

    def _list_enabled_namespaces(self) -> Set[str]:
        assert self._core_v1_api is not None
        result = self._core_v1_api.list_namespace(
            label_selector=TENANT_KEYS_LABEL_SELECTOR,
            _request_timeout=(_WATCH_CONNECT_TIMEOUT_SECONDS, _LIST_READ_TIMEOUT_SECONDS),
        )
        return {ns.metadata.name for ns in result.items or [] if ns.metadata and ns.metadata.name}

    def _refresh_namespaces(self) -> None:
        enabled = self._list_enabled_namespaces()
        with self._lock:
            if enabled == self._enabled_namespaces:
                return
            self._enabled_namespaces = enabled
            changed_entries = self._rebuild_locked()
        self._notify(changed_entries)

    def _list(self) -> None:
        assert self._core_v1_api is not None
        enabled = self._list_enabled_namespaces()
        result = self._core_v1_api.list_config_map_for_all_namespaces(
            label_selector=TENANT_KEYS_LABEL_SELECTOR,
            # Without this a half-open connection hangs startup or the watcher.
            _request_timeout=(_WATCH_CONNECT_TIMEOUT_SECONDS, _LIST_READ_TIMEOUT_SECONDS),
        )
        config_maps: Dict[_ConfigMapKey, Dict[str, str]] = {}
        for cm in result.items or []:
            parsed = _key_and_data(cm)
            if parsed is not None:
                config_maps[parsed[0]] = parsed[1]

        now = time.monotonic()
        with self._lock:
            self._enabled_namespaces = enabled
            self._config_maps = config_maps
            self._resource_version = result.metadata.resource_version if result.metadata else None
            self._last_list_at = now
            self._last_contact_at = now
            changed_entries = self._rebuild_locked()
        self._needs_list = False
        self._notify(changed_entries)

    def _watch_once(self) -> None:
        assert self._core_v1_api is not None
        w = watch.Watch()
        with self._lock:
            self._active_watch = w
            should_stop = self._stop.is_set()
        if should_stop:
            with self._lock:
                if self._active_watch is w:
                    self._active_watch = None
            w.stop()
            return
        try:
            for event in w.stream(
                self._core_v1_api.list_config_map_for_all_namespaces,
                label_selector=TENANT_KEYS_LABEL_SELECTOR,
                resource_version=self._resource_version,
                timeout_seconds=self._watch_timeout_seconds,
                # Without this a half-open connection parks the thread forever.
                _request_timeout=(
                    _WATCH_CONNECT_TIMEOUT_SECONDS,
                    self._watch_timeout_seconds + _WATCH_READ_TIMEOUT_BUFFER_SECONDS,
                ),
            ):
                if self._stop.is_set():
                    return
                self._apply_event(event)
        finally:
            with self._lock:
                if self._active_watch is w:
                    self._active_watch = None
            w.stop()

        # The stream ran to its server-side timeout, so the view is still current.
        with self._lock:
            self._last_contact_at = time.monotonic()

    def _apply_event(self, event: object) -> None:
        if not isinstance(event, dict):
            return
        event_type = event.get("type")
        obj = event.get("object")
        if not isinstance(obj, V1ConfigMap):
            return
        parsed = _key_and_data(obj)
        if parsed is None:
            return
        key, data = parsed
        resource_version = obj.metadata.resource_version if obj.metadata else None
        if event_type in ("ADDED", "MODIFIED") and key[0] not in self._enabled_namespaces:
            # Onboarding usually labels the namespace just before adding keys;
            # pick that up now instead of at the next watch stream.
            self._refresh_namespaces()

        with self._lock:
            if event_type == "DELETED":
                self._config_maps.pop(key, None)
            elif event_type in ("ADDED", "MODIFIED"):
                self._config_maps[key] = data
            else:
                return
            if resource_version:
                self._resource_version = resource_version
            self._last_contact_at = time.monotonic()
            changed_entries = self._rebuild_locked()
        self._notify(changed_entries)

    def _rebuild_locked(self) -> Optional[List[TenantEntry]]:
        """Swap the lookup while the caller holds the lock; return entries if tenants changed."""
        # Swapping in the same critical section as the state update keeps a
        # concurrent lookup from authenticating a key the event just revoked.
        lookup = _build_lookup(self._config_maps, self._enabled_namespaces)
        entries = _unique_entries(lookup)
        changed = entries != _unique_entries(self._lookup)
        self._lookup = lookup
        return entries if changed else None

    def _notify(self, entries: Optional[List[TenantEntry]]) -> None:
        if entries is not None:
            logger.info(f"Loaded {len(entries)} tenant(s) from labeled ConfigMaps")
            for cb in self._callbacks:
                try:
                    cb(entries)
                except Exception:
                    logger.exception("Tenant reload callback failed")


def _unique_entries(lookup: Dict[_LookupKey, TenantEntry]) -> List[TenantEntry]:
    seen: Dict[str, TenantEntry] = {}
    for entry in lookup.values():
        seen[entry.namespace] = entry
    return sorted(seen.values(), key=lambda e: e.namespace)
