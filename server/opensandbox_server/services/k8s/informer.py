# Copyright 2025 The OpenSandbox Authors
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

"""Lightweight informer-style cache for namespaced custom resources."""

import logging
import math
import threading
import time
from collections import deque
from dataclasses import dataclass
from typing import Any, Callable, Deque, Dict, List, Optional

from kubernetes import watch
from kubernetes.client import ApiException

logger = logging.getLogger(__name__)

# An idle watch sends nothing until the server closes the stream at
# ``timeout_seconds``, so the client read timeout must sit above it.
_WATCH_READ_TIMEOUT_BUFFER_SECONDS = 10
_WATCH_CONNECT_TIMEOUT_SECONDS = 10
_MAX_BACKOFF_SECONDS = 30.0
_SHORT_WATCH_SECONDS = 1.0
# Per-object resourceVersions applied since the last LIST, kept so a write
# response that arrives after its own WATCH event is recognised as observed.
_OBSERVED_RESOURCE_VERSIONS_PER_OBJECT = 16


def _object_uid(obj: Optional[Dict[str, Any]]) -> Optional[str]:
    metadata = obj.get("metadata") if obj else None
    return metadata.get("uid") if isinstance(metadata, dict) else None


def _replaced_uid(previous: Dict[str, Any], current: Optional[Dict[str, Any]]) -> Optional[str]:
    """Only a transition away from a known UID proves which object is older."""
    previous_uid = _object_uid(previous)
    current_uid = _object_uid(current)
    if current is None or (current_uid and current_uid != previous_uid):
        return previous_uid
    return None


@dataclass(eq=False, slots=True)
class _PendingExternalWrite:
    """A distinct mutation that needs more than resourceVersion equality to confirm."""

    expected_uid: Optional[str]
    confirm: Optional[Callable[[Dict[str, Any]], bool]]
    # A live 404 can arrive while an older GET is still in flight. Keep the
    # absence's sequence separate from the original write order.
    absent_at: int = 0
    preserves_immutable: bool = False

    def matches(self, obj: Dict[str, Any], *, live: bool = False) -> bool:
        if self.expected_uid:
            uid = _object_uid(obj)
            if not uid:
                return False
            if uid != self.expected_uid:
                # Only a live read started after the write proves this UID is newer.
                return live
        if self.absent_at:
            return False
        if self.confirm is None:
            return live
        try:
            return bool(self.confirm(obj))
        except Exception:
            return False


def _is_confirmed_external_write(
    token: Any, obj: Optional[Dict[str, Any]], deleted_uid: Optional[str] = None
) -> bool:
    if not isinstance(token, _PendingExternalWrite):
        return False
    if token.expected_uid and token.expected_uid == deleted_uid:
        return True
    return obj is not None and token.matches(obj)


class WorkloadInformer:
    """Maintain a LIST/WATCH-owned cache of a namespaced custom resource."""

    def __init__(
        self,
        list_fn: Callable[..., Dict[str, Any]],
        resync_period_seconds: int = 300,
        watch_timeout_seconds: int = 60,
        enable_watch: bool = True,
        thread_name: str = "workload-informer",
        event_handler: Optional[Callable[[str, Dict[str, Any]], None]] = None,
    ):
        """
        Args:
            list_fn: Callable that lists the custom resource, with signature
                     ``list_fn(**kwargs) -> dict``.  Typically a bound method
                     like ``custom_api.list_namespaced_custom_object``.
            resync_period_seconds: int: Full-resync interval for the cache.
            watch_timeout_seconds: int: Per-stream watch timeout before restart.
            enable_watch: When False only the initial list is performed.
            thread_name: str: Name for the background thread, used in stack traces
                     and debuggers.  Should be unique per informer instance.
            event_handler: Optional reactor callback ``handler(event_type, object)``
                     invoked outside the cache lock for every watch event
                     (``ADDED``/``MODIFIED``/``DELETED``) and for every item of
                     an initial/reconciling LIST snapshot (``SYNC``). Handler
                     errors are logged and never kill the watch thread.
        """
        self.list_fn = list_fn
        self.resync_period_seconds = resync_period_seconds
        self.watch_timeout_seconds = watch_timeout_seconds
        self.enable_watch = enable_watch
        self._thread_name = thread_name
        self._event_handlers: List[Callable[[str, Dict[str, Any]], None]] = (
            [event_handler] if event_handler is not None else []
        )

        self._subscribers: Dict[str, List[Callable[[str, Dict[str, Any]], None]]] = {}

        self._cache: Dict[str, Dict[str, Any]] = {}
        self._lock = threading.RLock()
        self._resource_version: Optional[str] = None
        self._has_synced = False
        self._last_contact_at: Optional[float] = None
        self._invalidation_generation = 0
        # name -> {resourceVersion or _PendingExternalWrite: write sequence number}
        self._pending_writes: Dict[str, Dict[Any, int]] = {}
        # name -> {resourceVersion: uid} for non-deleting writes that preserve immutable fields
        self._pending_immutable_uids: Dict[str, Dict[str, str]] = {}
        self._observed_resource_versions: Dict[str, Deque[str]] = {}
        # A WATCH deletion can precede the RPC response, even across a same-name ADDED.
        self._last_deleted_uid: Dict[str, str] = {}
        # Without a UID, no WATCH event identifies the target. A live read
        # started after the latest absence covers all earlier ones for this name.
        self._anonymous_deletions: Dict[str, int] = {}
        self._write_sequence = 0
        self._stop_event = threading.Event()
        self._thread: Optional[threading.Thread] = None
        self._active_watch: Optional[watch.Watch] = None
        # Only the informer thread reads or writes this flag.
        self._missing_resource_reported = False

    @property
    def _staleness_limit_seconds(self) -> float:
        """One resync period, by which the cache should have been rebuilt, plus a watch cycle."""
        return self.resync_period_seconds + self.watch_timeout_seconds

    def start(self) -> None:
        if self._stop_event.is_set():
            return
        if self._thread and self._thread.is_alive():
            return

        self._thread = threading.Thread(
            target=self._run,
            name=self._thread_name,
            daemon=True,
        )
        self._thread.start()

    def stop(self) -> None:
        self._stop_event.set()
        with self._lock:
            active_watch = self._active_watch
        if active_watch is not None:
            active_watch.stop()

    def get_if_synced(self, name: str) -> Optional[Dict[str, Any]]:
        """Return a cached object only while the cache is safe to publish."""
        with self._lock:
            if (
                not self._cache_is_available()
                or name in self._pending_writes
                or name in self._anonymous_deletions
            ):
                return None
            return self._cache.get(name)

    def get_immutable_if_synced(self, name: str) -> Optional[Dict[str, Any]]:
        """Return a cached object when only non-deleting writes for its UID are pending.

        Only safe for callers that read creation-time immutable fields (such as
        ``metadata.uid``, creation-time annotations, or immutable ``spec`` bindings)
        and do not depend on mutable status, labels, or lifecycle-state fields.
        Any pending deletion, rollback, anonymous deletion, observed absence, or
        UID mismatch returns None so 404 and same-name recreation stay linearizable.
        """
        with self._lock:
            if not self._cache_is_available() or name in self._anonymous_deletions:
                return None
            cached = self._cache.get(name)
            if cached is None:
                return None
            pending = self._pending_writes.get(name)
            if not pending:
                return cached
            cached_uid = _object_uid(cached)
            if not cached_uid:
                return None
            immutable_rvs = self._pending_immutable_uids.get(name, {})
            for token in pending:
                if isinstance(token, str):
                    if immutable_rvs.get(token) != cached_uid:
                        return None
                    continue
                if (
                    not isinstance(token, _PendingExternalWrite)
                    or not token.preserves_immutable
                    or token.absent_at
                    or not token.expected_uid
                    or token.expected_uid != cached_uid
                ):
                    return None
            return cached

    def list_if_synced(self) -> Optional[List[Dict[str, Any]]]:
        """Return a cache snapshot, or None when callers must use the live API."""
        with self._lock:
            if not self._cache_is_available() or self._has_unobserved_writes():
                return None
            return list(self._cache.values())

    def _has_unobserved_writes(self) -> bool:
        """Return whether a snapshot could miss a completed write. Caller must hold ``_lock``."""
        if not self._anonymous_deletions.keys().isdisjoint(self._cache.keys()):
            return True
        for name, tokens in self._pending_writes.items():
            # A pending delete of an object already absent from the cache
            # cannot make a snapshot stale.
            if name in self._cache or any(
                not isinstance(token, _PendingExternalWrite) or not token.absent_at
                for token in tokens
            ):
                return True
        return False

    def _cache_is_available(self) -> bool:
        """Return whether cache reads are publishable. Caller must hold ``_lock``."""
        if self._stop_event.is_set() or not self._has_synced:
            return False
        if self._last_contact_at is None:
            return False
        return time.monotonic() - self._last_contact_at <= self._staleness_limit_seconds

    def add_event_handler(self, event_handler: Optional[Callable[[str, Dict[str, Any]], None]]) -> None:
        """Attach an additional reactor callback to a (possibly running) informer.

        Informers are created lazily by the first read path, which passes no
        handler; watch consumers that attach later register through this method
        so their handler is invoked for every subsequent event and resync.
        """
        if event_handler is None:
            return
        with self._lock:
            if event_handler not in self._event_handlers:
                self._event_handlers.append(event_handler)

    def subscribe(self, names: List[str], callback: Callable[[str, Dict[str, Any]], None]) -> Callable[[], None]:
        """Subscribe to named resource changes; return an idempotent unsubscribe."""
        names = list(dict.fromkeys(names))
        with self._lock:
            for name in names:
                self._subscribers.setdefault(name, []).append(callback)

        subscribed = True

        def unsubscribe() -> None:
            nonlocal subscribed
            with self._lock:
                if not subscribed:
                    return
                subscribed = False
                for name in names:
                    callbacks = self._subscribers.get(name, [])
                    if callback in callbacks:
                        callbacks.remove(callback)
                    if not callbacks:
                        self._subscribers.pop(name, None)

        return unsubscribe

    def invalidate(self) -> None:
        """Make the published cache unavailable after a mutation it cannot track per object.

        Used for writes made by an external control plane and for write
        responses that do not identify the written object.

        The cached objects and watch cursor remain owned exclusively by LIST/WATCH.
        A generation change also prevents an in-flight LIST from publishing a
        snapshot that may not include the completed mutation.
        """
        with self._lock:
            self._invalidation_generation += 1
            self._has_synced = False

    @property
    def write_sequence(self) -> int:
        """Order live reads against tracked writes and observed absences."""
        with self._lock:
            return self._write_sequence

    def track_write(self, response: Any, *, start_sequence: Optional[int] = None) -> None:
        """Bypass the cache for one object until WATCH or LIST reflects a write.

        ``response`` is the object returned by a successful create or patch.
        Its resourceVersion is only compared for equality with WATCH and LIST
        state, and never written into the cache. Other objects stay cached.
        A sequence sampled before the RPC proves which absences it supersedes.
        """
        metadata = response.get("metadata") if isinstance(response, dict) else None
        name = metadata.get("name") if isinstance(metadata, dict) else None
        resource_version = metadata.get("resourceVersion") if isinstance(metadata, dict) else None
        if not name or not resource_version:
            self.invalidate()
            return
        immutable_uid = (
            _object_uid(response)
            if isinstance(metadata, dict) and not metadata.get("deletionTimestamp")
            else None
        )
        self._add_pending_write(
            name,
            resource_version,
            start_sequence=start_sequence,
            immutable_uid=immutable_uid,
        )

    def track_delete(self, name: str, response: Any) -> None:
        """Bypass the cache for one object until WATCH or LIST reflects a delete.

        A returned object can be confirmed by its resourceVersion. Kubernetes
        Status responses may identify the deleted object via details.uid.
        Without either, a same-name object needs a later live read, resync
        or a create known to have started after this deletion.
        """
        obj = response if isinstance(response, dict) else {}
        metadata = obj.get("metadata")
        details = obj.get("details")
        uid = _object_uid(obj)
        version = None
        if isinstance(metadata, dict) and metadata.get("name") == name:
            version = metadata.get("resourceVersion")
        if not uid and isinstance(details, dict) and details.get("name", name) == name:
            uid = details.get("uid")
        self._add_pending_write(name, version, deleted_uid=uid)

    def track_external_write(
        self,
        name: str,
        *,
        expected_uid: Optional[str] = None,
        confirm: Optional[Callable[[Dict[str, Any]], bool]] = None,
        pre_delete_resource_version: Optional[str] = None,
        preserves_immutable: bool = False,
    ) -> None:
        """Bypass the cache for one object after an external write lacking resourceVersion.

        Other objects stay cached and in-flight LIST resyncs are not aborted.
        When ``confirm`` is provided, a cached or incoming WATCH/LIST object
        satisfying ``confirm(obj)`` clears the pending write immediately.
        While synced, a live GET/LIST can pin the observed ``resourceVersion``
        if there is no predicate or the object satisfies it. A full resync
        started after the write clears it unconditionally.

        Pass the target UID when known. A different UID in the cache could
        predate the write, so only an observed deletion supersedes the target.
        The exact pre-delete resourceVersion also proves a subsequent absence.
        """
        if not name:
            self.invalidate()
            return
        with self._lock:
            self._write_sequence += 1
            # A LIST resets the version history. If we saw the exact pre-delete
            # version since then and the object is gone, WATCH already removed it.
            # Absence alone could just mean WATCH hasn't delivered ADDED yet.
            if (
                pre_delete_resource_version
                and name not in self._cache
                and pre_delete_resource_version in self._observed_resource_versions.get(name, ())
            ):
                return
            token = _PendingExternalWrite(
                expected_uid,
                confirm,
                preserves_immutable=bool(preserves_immutable and expected_uid),
            )
            if _is_confirmed_external_write(
                token, self._cache.get(name), self._last_deleted_uid.get(name)
            ):
                return
            self._pending_writes.setdefault(name, {})[token] = self._write_sequence

    def observe_live_get(
        self,
        name: str,
        obj: Optional[Dict[str, Any]],
        read_write_sequence: int,
    ) -> None:
        """Refine pending external writes for ``name`` using a live API GET result.

        Never writes ``obj`` into ``_cache`` or advances ``_resource_version``.
        Only external writes recorded at or before ``read_write_sequence`` are
        promoted to the returned ``resourceVersion`` or marked absent on 404.
        A live replacement supersedes the old UID. For the same UID the
        confirmation predicate still gates promotion.
        """
        with self._lock:
            self._promote_external_writes_locked(name, obj, read_write_sequence)

    def observe_live_list(
        self,
        items: List[Dict[str, Any]],
        read_write_sequence: int,
        *,
        complete: bool = False,
    ) -> None:
        """Refine pending writes using a live API LIST result.

        When ``complete`` is True (no label selector), pending writes for names
        absent from ``items`` are marked absent.
        """
        with self._lock:
            tracked_names = {
                name
                for name, tokens in self._pending_writes.items()
                if any(
                    (
                        isinstance(token, _PendingExternalWrite)
                        or token in self._pending_immutable_uids.get(name, {})
                    )
                    and seq <= read_write_sequence
                    for token, seq in tokens.items()
                )
            }
            tracked_names.update(
                name for name, seq in self._anonymous_deletions.items() if seq <= read_write_sequence
            )
            if not tracked_names:
                return
            items_by_name: Dict[str, Dict[str, Any]] = {}
            for item in items:
                if not isinstance(item, dict):
                    continue
                item_name = (item.get("metadata") or {}).get("name")
                if item_name in tracked_names:
                    items_by_name[item_name] = item
            for name in tracked_names:
                if name in items_by_name:
                    self._promote_external_writes_locked(
                        name, items_by_name[name], read_write_sequence
                    )
                elif complete:
                    self._promote_external_writes_locked(name, None, read_write_sequence)

    def _promote_external_writes_locked(
        self,
        name: str,
        obj: Optional[Dict[str, Any]],
        read_write_sequence: int,
    ) -> None:
        """Promote satisfied external writes and record live absences. Caller must hold ``_lock``."""
        # An in-flight LIST can skip this version and start WATCH past it.
        # Keep the predicate so the newer snapshot can confirm the write.
        if obj is not None and not self._has_synced:
            return
        tokens = self._pending_writes.get(name, {})
        immutable_rvs = self._pending_immutable_uids.get(name, {})
        eligible = [
            (token, seq) for token, seq in tokens.items()
            if isinstance(token, _PendingExternalWrite) and seq <= read_write_sequence
        ]
        eligible_immutable_rvs = [
            (token, seq) for token, seq in tokens.items()
            if isinstance(token, str) and token in immutable_rvs and seq <= read_write_sequence
        ]
        absence = self._anonymous_deletions.get(name, 0)
        covers_absence = 0 < absence <= read_write_sequence
        if not eligible and not eligible_immutable_rvs and not covers_absence:
            return
        if obj is None:
            # An older in-flight read cannot undo this observation.
            self._write_sequence += 1
            covered_uids: set[str] = set()
            for token, _ in eligible:
                if token.expected_uid:
                    token.absent_at = self._write_sequence
                    token.preserves_immutable = False
                    covered_uids.add(token.expected_uid)
                else:
                    del tokens[token]
                    covers_absence = True
            last_deleted_uid = self._last_deleted_uid.get(name)
            is_cached = name in self._cache
            absent_uids: set[str] = set()
            for rv, _ in eligible_immutable_rvs:
                immutable_uid = immutable_rvs.pop(rv, None)
                if (
                    immutable_uid
                    and immutable_uid not in covered_uids
                    and (not self._has_synced or is_cached or immutable_uid != last_deleted_uid)
                ):
                    absent_uids.add(immutable_uid)
            for immutable_uid in absent_uids:
                tokens[
                    _PendingExternalWrite(
                        immutable_uid, None, absent_at=self._write_sequence
                    )
                ] = self._write_sequence
            if not immutable_rvs:
                self._pending_immutable_uids.pop(name, None)
            if covers_absence:
                self._anonymous_deletions[name] = self._write_sequence
            if tokens:
                self._pending_writes[name] = tokens
            else:
                self._pending_writes.pop(name, None)
                self._pending_immutable_uids.pop(name, None)
            return
        metadata = obj.get("metadata") if isinstance(obj, dict) else None
        replacement = metadata.get("resourceVersion") if isinstance(metadata, dict) else None
        if not replacement:
            return
        live_uid = (
            _object_uid(obj)
            if isinstance(metadata, dict) and not metadata.get("deletionTimestamp")
            else None
        )
        max_seq = self._anonymous_deletions.pop(name) if covers_absence else 0
        all_preserve_immutable = not covers_absence
        for token, seq in eligible:
            if token.absent_at > read_write_sequence or not token.matches(obj, live=True):
                continue
            all_preserve_immutable = (
                all_preserve_immutable
                and token.preserves_immutable
                and bool(live_uid)
                and token.expected_uid == live_uid
            )
            del tokens[token]
            max_seq = max(max_seq, seq)
        for rv, seq in eligible_immutable_rvs:
            if immutable_rvs.get(rv) == live_uid:
                continue
            immutable_rvs.pop(rv, None)
            all_preserve_immutable = False
            max_seq = max(max_seq, seq)
        if not immutable_rvs:
            self._pending_immutable_uids.pop(name, None)
        if max_seq and replacement not in self._observed_resource_versions.get(name, ()):
            already_tracked = replacement in tokens
            tokens[replacement] = max(tokens.get(replacement, 0), max_seq)
            existing_uid = self._pending_immutable_uids.get(name, {}).get(replacement)
            if (
                all_preserve_immutable
                and live_uid
                and (not already_tracked or existing_uid == live_uid)
            ):
                self._pending_immutable_uids.setdefault(name, {})[replacement] = live_uid
            elif name in self._pending_immutable_uids:
                self._pending_immutable_uids[name].pop(replacement, None)
        if tokens:
            self._pending_writes[name] = tokens
        else:
            self._pending_writes.pop(name, None)
            self._pending_immutable_uids.pop(name, None)

    def _add_pending_write(
        self,
        name: str,
        resource_version: Optional[str],
        *,
        deleted_uid: Optional[str] = None,
        start_sequence: Optional[int] = None,
        immutable_uid: Optional[str] = None,
    ) -> None:
        with self._lock:
            self._write_sequence += 1
            if start_sequence is not None and self._anonymous_deletions.get(name, 0) <= start_sequence:
                self._anonymous_deletions.pop(name, None)
            # The WATCH event may have been applied before the write returned;
            # a no-op patch returns the resourceVersion already cached.
            if resource_version and resource_version in self._observed_resource_versions.get(name, ()):
                return
            if deleted_uid and deleted_uid == self._last_deleted_uid.get(name):
                return
            if not resource_version and not deleted_uid:
                # RPC replies can arrive out of mutation order. A later
                # track_write can still describe the object just deleted.
                self._anonymous_deletions[name] = self._write_sequence
                return
            token: str | _PendingExternalWrite
            if not resource_version:
                token = _PendingExternalWrite(deleted_uid, None, absent_at=self._write_sequence)
            elif deleted_uid:
                token = _PendingExternalWrite(
                    deleted_uid, lambda cr: cr["metadata"].get("resourceVersion") == resource_version
                )
            else:
                token = resource_version
                already_tracked = resource_version in self._pending_writes.get(name, {})
                existing_uid = self._pending_immutable_uids.get(name, {}).get(resource_version)
                if immutable_uid and (not already_tracked or existing_uid == immutable_uid):
                    self._pending_immutable_uids.setdefault(name, {})[resource_version] = immutable_uid
                elif name in self._pending_immutable_uids:
                    self._pending_immutable_uids[name].pop(resource_version, None)
            self._pending_writes.setdefault(name, {})[token] = self._write_sequence

    def _confirm_pending_write(
        self,
        name: str,
        resource_version: Optional[str],
        deleted: bool,
        obj: Optional[Dict[str, Any]] = None,
    ) -> None:
        """Drop pending writes that a WATCH event reflects. Caller must hold ``_lock``."""
        if resource_version:
            observed = self._observed_resource_versions.get(name)
            if observed is None:
                observed = deque(maxlen=_OBSERVED_RESOURCE_VERSIONS_PER_OBJECT)
                self._observed_resource_versions[name] = observed
            observed.append(resource_version)
        tokens = self._pending_writes.get(name)
        if not tokens:
            return
        if resource_version:
            tokens.pop(resource_version, None)
            if name in self._pending_immutable_uids:
                self._pending_immutable_uids[name].pop(resource_version, None)
        for token in list(tokens):
            if _is_confirmed_external_write(
                token, None if deleted else obj, self._last_deleted_uid.get(name)
            ):
                del tokens[token]
        if not tokens:
            del self._pending_writes[name]
            self._pending_immutable_uids.pop(name, None)

    def _run(self) -> None:
        backoff = 1.0
        last_full_resync_at: Optional[float] = None
        while not self._stop_event.is_set():
            try:
                if not self._has_synced:
                    published = self._full_resync()
                    if not published:
                        logger.debug("Informer full resync invalidated before publication")
                        backoff = self._wait_before_retry(backoff)
                        continue
                    last_full_resync_at = time.monotonic()
                    backoff = 1.0
                    self._missing_resource_reported = False

                if not self.enable_watch:
                    self._stop_event.wait(self.resync_period_seconds)
                    self._has_synced = False  # trigger a fresh list on next loop
                    continue

                if last_full_resync_at is None:
                    last_full_resync_at = time.monotonic()
                remaining_resync_seconds = self.resync_period_seconds - (
                    time.monotonic() - last_full_resync_at
                )
                if remaining_resync_seconds <= 0:
                    self._has_synced = False
                    continue

                watch_timeout_seconds = min(
                    self.watch_timeout_seconds,
                    max(1, math.ceil(remaining_resync_seconds)),
                )
                started_at = time.monotonic()
                saw_event = self._run_watch_loop(watch_timeout_seconds)
                if self._stop_event.is_set():
                    break

                now = time.monotonic()
                until_resync = self.resync_period_seconds - (now - last_full_resync_at)
                if until_resync <= 0:
                    self._has_synced = False
                elif self._has_synced and not saw_event and now - started_at < _SHORT_WATCH_SECONDS:
                    # A proxy can close an empty stream without raising. Avoid a
                    # reconnect loop without delaying the next scheduled LIST.
                    backoff = self._wait_before_retry(min(backoff, until_resync))
                    continue
                backoff = 1.0
            except ApiException as exc:
                if exc.status == 410:
                    # Resource version too old; force a fresh list on next loop.
                    self._resource_version = None
                    self._has_synced = False
                else:
                    self._log_api_error(exc)
                    self._has_synced = False
                    backoff = self._wait_before_retry(backoff)
            except Exception as exc:  # pragma: no cover - defensive
                logger.warning(f"Unexpected error in informer {self._thread_name}: {exc}", exc_info=True)
                self._has_synced = False
                backoff = self._wait_before_retry(backoff)

    def _log_api_error(self, exc: ApiException) -> None:
        """Log a failed LIST or WATCH without flooding the log while a resource is absent.

        A 404 means the API server does not serve the resource, typically
        because its CRD is not installed. That stays true until someone
        installs it, so it is reported once per outage and retried quietly.
        """
        if exc.status != 404:
            logger.warning(f"Informer {self._thread_name} watch error: {exc}", exc_info=True)
            return
        if self._missing_resource_reported:
            logger.debug(f"Informer {self._thread_name}: resource still not served (404)")
            return
        self._missing_resource_reported = True
        logger.warning(
            f"Informer {self._thread_name}: the API server does not serve this resource (404); "
            "its CRD is probably not installed. Retrying in the background."
        )

    def _wait_before_retry(self, backoff: float) -> float:
        """Wait interruptibly and return the next bounded retry delay."""
        self._stop_event.wait(backoff)
        return min(backoff * 2, _MAX_BACKOFF_SECONDS)

    def _full_resync(self) -> bool:
        """Atomically publish a full LIST snapshot unless a mutation invalidated it."""
        with self._lock:
            start_generation = self._invalidation_generation
            start_write_sequence = self._write_sequence

        resp = self.list_fn()

        # list response is a dict for CustomObjectsApi
        items = resp.get("items", [])
        metadata = resp.get("metadata", {})
        resource_version = metadata.get("resourceVersion")

        # Build new cache outside the lock to avoid blocking readers
        new_cache: Dict[str, Dict[str, Any]] = {}
        for item in items:
            name = item.get("metadata", {}).get("name")
            if name:
                new_cache[name] = item

        with self._lock:
            if self._invalidation_generation != start_generation:
                return False

            # A relist can skip the DELETED event of an object we had cached.
            self._last_deleted_uid = {
                name: uid
                for name, old in self._cache.items()
                if (uid := _replaced_uid(old, new_cache.get(name)))
            }
            self._cache = new_cache
            self._resource_version = resource_version
            self._has_synced = True
            self._last_contact_at = time.monotonic()
            self._observed_resource_versions = {}
            self._anonymous_deletions = {
                name: seq for name, seq in self._anonymous_deletions.items() if seq > start_write_sequence
            }
            for name, item in new_cache.items():
                item_resource_version = item.get("metadata", {}).get("resourceVersion")
                if item_resource_version:
                    observed = deque(maxlen=_OBSERVED_RESOURCE_VERSIONS_PER_OBJECT)
                    observed.append(item_resource_version)
                    self._observed_resource_versions[name] = observed
            # A LIST covers previously completed writes, but a live absence
            # observed during the LIST can supersede an item in its snapshot.
            pending_writes: Dict[str, Dict[Any, int]] = {}
            for name, tokens in self._pending_writes.items():
                observed_tokens = self._observed_resource_versions.get(name, ())
                item = new_cache.get(name)
                remaining = {
                    token: sequence
                    for token, sequence in tokens.items()
                    if (
                        sequence > start_write_sequence
                        or (
                            item is not None
                            and isinstance(token, _PendingExternalWrite)
                            and token.absent_at > start_write_sequence
                        )
                    )
                    and token not in observed_tokens
                    and not _is_confirmed_external_write(
                        token, item, self._last_deleted_uid.get(name)
                    )
                }
                if remaining:
                    pending_writes[name] = remaining
            self._pending_writes = pending_writes
            self._pending_immutable_uids = {
                name: {
                    rv: uid
                    for rv, uid in rvs.items()
                    if rv in pending_writes.get(name, {})
                }
                for name, rvs in self._pending_immutable_uids.items()
                if name in pending_writes
            }
            self._pending_immutable_uids = {
                name: rvs for name, rvs in self._pending_immutable_uids.items() if rvs
            }

        # React to the snapshot outside the lock: a LIST reconciles objects
        # that changed while no watch was connected (startup, reconnect).
        if self._event_handlers or self._subscribers:
            for item in new_cache.values():
                self._dispatch_event("SYNC", item)
        return True

    def _run_watch_loop(self, timeout_seconds: int) -> bool:
        """Run one watch and report whether it delivered any events."""
        saw_event = False
        w = watch.Watch()
        with self._lock:
            self._active_watch = w
            if self._stop_event.is_set():
                self._active_watch = None
                return False
        try:
            for event in w.stream(
                self.list_fn,
                resource_version=self._resource_version,
                timeout_seconds=timeout_seconds,
                # Without this a half-open connection parks the thread forever.
                _request_timeout=(
                    _WATCH_CONNECT_TIMEOUT_SECONDS,
                    timeout_seconds + _WATCH_READ_TIMEOUT_BUFFER_SECONDS,
                ),
            ):
                if self._stop_event.is_set():
                    break
                if not isinstance(event, dict):
                    raise TypeError("Informer watch returned a non-dict event")
                saw_event = True
                self._handle_event(event)
        finally:
            with self._lock:
                if self._active_watch is w:
                    self._active_watch = None
            w.stop()

        # The stream ran to completion, so the API server is still reachable.
        with self._lock:
            self._last_contact_at = time.monotonic()
        return saw_event

    def _handle_event(self, event: Dict[str, Any]) -> None:
        obj = event.get("object")
        if obj is None:
            return

        if not isinstance(obj, dict):
            try:
                obj = obj.to_dict()
            except Exception:
                return

        metadata = obj.get("metadata", {})
        name = metadata.get("name")
        if not name:
            return

        event_type = event.get("type")
        with self._lock:
            previous = self._cache.get(name)
            if event_type == "DELETED":
                uid = metadata.get("uid")
                if uid:
                    self._last_deleted_uid[name] = uid
                if not uid or _object_uid(previous) in (None, uid):
                    self._cache.pop(name, None)
            else:
                if event_type == "ADDED" and previous is not None:
                    if replaced := _replaced_uid(previous, obj):
                        self._last_deleted_uid[name] = replaced
                self._cache[name] = obj
            resource_version = metadata.get("resourceVersion")
            self._confirm_pending_write(
                name, resource_version, deleted=event_type == "DELETED", obj=obj
            )
            if resource_version:
                # resourceVersion is opaque. Watch stream order, not numeric
                # comparison, determines the last consumed cursor.
                self._resource_version = resource_version
            else:
                # The cache update is retained internally, but cannot be
                # published until a LIST supplies a trustworthy cursor again.
                self._has_synced = False

        # Dispatch the reactor outside the cache lock so handlers can read
        # the cache (or do slow work) without deadlocking the watch thread.
        self._dispatch_event(event_type, obj)

    def _dispatch_event(self, event_type: Optional[str], obj: Dict[str, Any]) -> None:
        """Invoke the reactor callbacks; handler failures never kill the watch."""
        with self._lock:
            handlers = tuple(self._event_handlers)
            callbacks = tuple(self._subscribers.get(obj.get("metadata", {}).get("name"), ()))
        for handler in handlers:
            try:
                handler(event_type or "", obj)
            except Exception as exc:  # noqa: BLE001 - isolation by design
                logger.warning(f"Informer event handler failed: {exc}", exc_info=True)

        for callback in callbacks:
            try:
                callback(event_type or "", obj)
            except Exception as exc:  # noqa: BLE001 - isolation by design
                logger.warning(f"Informer subscriber failed: {exc}", exc_info=True)
