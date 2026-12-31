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

import threading
import time
from unittest.mock import MagicMock, patch

import pytest
from kubernetes.client import ApiException

from opensandbox_server.services.k8s.informer import WorkloadInformer


def _make_informer(**kwargs) -> WorkloadInformer:
    """Return a WorkloadInformer with a mocked list_fn (watch disabled)."""
    list_fn = kwargs.pop("list_fn", MagicMock(return_value={"items": [], "metadata": {}}))
    enable_watch = kwargs.pop("enable_watch", False)
    return WorkloadInformer(list_fn=list_fn, enable_watch=enable_watch, **kwargs)


def _list_response(*names: str) -> dict:
    """Build a fake CustomObjects list API response."""
    return {
        "metadata": {"resourceVersion": "42"},
        "items": [{"metadata": {"name": n, "resourceVersion": "1"}} for n in names],
    }


class TestWorkloadInformerInit:
    def test_cache_is_unavailable_before_start(self):
        """Cache reads fall back before the first list completes."""
        informer = _make_informer()
        assert informer.list_if_synced() is None

    def test_get_returns_none_before_sync(self):
        informer = _make_informer()
        assert informer.get_if_synced("anything") is None

    def test_resync_and_watch_params_stored(self):
        informer = _make_informer(resync_period_seconds=120, watch_timeout_seconds=30)
        assert informer.resync_period_seconds == 120
        assert informer.watch_timeout_seconds == 30

class TestWorkloadInformerFullResync:
    def test_full_resync_populates_cache(self):
        list_fn = MagicMock(return_value=_list_response("alpha", "beta"))
        informer = _make_informer(list_fn=list_fn)
        assert informer._full_resync() is True

        assert informer.get_if_synced("alpha") is not None
        assert informer.get_if_synced("beta") is not None
        assert informer.get_if_synced("gamma") is None

    def test_full_resync_publishes_cache(self):
        list_fn = MagicMock(return_value=_list_response("x"))
        informer = _make_informer(list_fn=list_fn)
        informer._full_resync()
        assert informer.list_if_synced() is not None

    def test_full_resync_preserves_opaque_resource_version(self):
        """LIST cursor is stored without parsing or comparison."""
        response = _list_response("x")
        response["metadata"]["resourceVersion"] = "rv:abc/7"
        informer = _make_informer(list_fn=MagicMock(return_value=response))

        assert informer._full_resync() is True
        assert informer._resource_version == "rv:abc/7"

    def test_full_resync_replaces_stale_cache(self):
        list_fn = MagicMock(return_value=_list_response("old"))
        informer = _make_informer(list_fn=list_fn)
        informer._full_resync()
        assert informer.get_if_synced("old") is not None

        list_fn.return_value = _list_response("new")
        informer._full_resync()
        assert informer.get_if_synced("old") is None
        assert informer.get_if_synced("new") is not None

    def test_full_resync_abandons_snapshot_invalidated_during_list(self):
        """An in-flight LIST cannot publish across a completed direct mutation."""
        list_started = threading.Event()
        release_list = threading.Event()

        def list_fn():
            list_started.set()
            assert release_list.wait(timeout=2)
            return _list_response("candidate")

        informer = _make_informer(list_fn=list_fn)
        old = {"metadata": {"name": "old", "resourceVersion": "old-item-rv"}}
        informer._cache = {"old": old}
        informer._resource_version = "old-cursor"
        informer._last_contact_at = 123.0
        informer._has_synced = True
        result = []
        thread = threading.Thread(target=lambda: result.append(informer._full_resync()))

        thread.start()
        assert list_started.wait(timeout=2)
        informer.invalidate()
        release_list.set()
        thread.join(timeout=2)

        assert not thread.is_alive()
        assert result == [False]
        assert informer._cache == {"old": old}
        assert informer._resource_version == "old-cursor"
        assert informer._last_contact_at == 123.0
        assert informer.list_if_synced() is None

        informer.list_fn = MagicMock(return_value=_list_response("recovered"))
        assert informer._full_resync() is True
        assert informer.get_if_synced("old") is None
        assert informer.get_if_synced("recovered") is not None
        assert informer.list_if_synced() is not None

    def test_full_resync_build_failure_does_not_partially_publish(self):
        """Malformed LIST items leave all published state untouched."""
        informer = _make_informer(list_fn=MagicMock(return_value=_list_response("old")))
        assert informer._full_resync() is True
        old_cache = informer._cache
        old_cursor = informer._resource_version
        old_contact = informer._last_contact_at
        informer.list_fn.return_value = {
            "metadata": {"resourceVersion": "new-cursor"},
            "items": [{"metadata": {"name": "new"}}, None],
        }

        with pytest.raises(AttributeError):
            informer._full_resync()

        assert informer._cache is old_cache
        assert informer._resource_version == old_cursor
        assert informer._last_contact_at == old_contact


class TestWorkloadInformerInvalidation:
    def test_invalidate_marks_cache_unsynced_without_changing_cache_or_cursor(self):
        informer = _make_informer(list_fn=MagicMock(return_value=_list_response("foo")))
        assert informer._full_resync() is True
        cached = informer.get_if_synced("foo")
        cursor = informer._resource_version

        informer.invalidate()

        assert informer.list_if_synced() is None
        assert informer._cache["foo"] is cached
        assert informer._resource_version == cursor
        assert informer._invalidation_generation == 1


def _obj(name: str, resource_version: str, *, uid: str = "") -> dict:
    metadata = {"name": name, "resourceVersion": resource_version}
    if uid:
        metadata["uid"] = uid
    return {"metadata": metadata}


class TestWorkloadInformerPendingWrites:
    def _synced_informer(self, *items: dict) -> WorkloadInformer:
        informer = _make_informer(
            list_fn=MagicMock(return_value={"metadata": {"resourceVersion": "42"}, "items": list(items)})
        )
        assert informer._full_resync() is True
        return informer

    def test_write_hides_only_written_object_until_watch_confirms(self):
        other = _obj("other", "1")
        informer = self._synced_informer(_obj("foo", "1"), other)

        informer.track_write(_obj("foo", "rv-b"))

        assert informer.get_if_synced("foo") is None
        assert informer.get_if_synced("other") is other
        assert informer.list_if_synced() is None
        assert informer._has_synced is True
        assert informer._invalidation_generation == 0

        # An earlier write by someone else does not confirm this one.
        informer._handle_event({"type": "MODIFIED", "object": _obj("foo", "rv-a")})
        assert informer.get_if_synced("foo") is None

        confirmed = _obj("foo", "rv-b")
        informer._handle_event({"type": "MODIFIED", "object": confirmed})
        assert informer.get_if_synced("foo") is confirmed
        assert informer.list_if_synced() is not None

    def test_write_response_after_its_watch_event_does_not_block(self):
        informer = self._synced_informer(_obj("foo", "1"))
        informer._handle_event({"type": "MODIFIED", "object": _obj("foo", "2")})
        informer._handle_event({"type": "MODIFIED", "object": _obj("foo", "3")})

        informer.track_write(_obj("foo", "2"))

        assert informer.get_if_synced("foo") == _obj("foo", "3")
        assert informer.list_if_synced() is not None

    def test_noop_patch_with_cached_resource_version_does_not_block(self):
        cached = _obj("foo", "1")
        informer = self._synced_informer(cached)

        informer.track_write(_obj("foo", "1"))

        assert informer.get_if_synced("foo") is cached

    def test_concurrent_writes_wait_for_every_watch_event(self):
        informer = self._synced_informer(_obj("foo", "1"))
        informer.track_write(_obj("foo", "3"))
        informer.track_write(_obj("foo", "2"))

        informer._handle_event({"type": "MODIFIED", "object": _obj("foo", "2")})
        assert informer.get_if_synced("foo") is None

        informer._handle_event({"type": "MODIFIED", "object": _obj("foo", "3")})
        assert informer.get_if_synced("foo") == _obj("foo", "3")

    def test_status_delete_waits_for_deleted_event(self):
        informer = self._synced_informer(_obj("foo", "1"), _obj("other", "1"))

        informer.track_delete("foo", {"kind": "Status", "status": "Success"})

        assert informer.get_if_synced("foo") is None
        assert informer.get_if_synced("other") == _obj("other", "1")
        assert informer.list_if_synced() is None

        informer._handle_event({"type": "DELETED", "object": _obj("foo", "2")})
        assert informer.list_if_synced() == [_obj("other", "1")]
        assert informer._pending_writes == {}

    @pytest.mark.parametrize("known_start", [False, True])
    def test_delayed_delete_does_not_confirm_same_name_recreation(self, known_start):
        other = _obj("other", "1")
        informer = self._synced_informer(_obj("foo", "old"), other)
        informer.track_delete("foo", {"kind": "Status", "status": "Success"})
        replacement = _obj("foo", "new")
        start_sequence = informer.write_sequence if known_start else None
        informer.track_write(replacement, start_sequence=start_sequence)

        # Both API calls returned before the watch caught up with the delete.
        informer._handle_event({"type": "DELETED", "object": _obj("foo", "deleted")})
        assert informer.list_if_synced() is None
        assert informer.get_if_synced("other") is other

        informer._handle_event({"type": "ADDED", "object": replacement})
        if not known_start:
            # The anonymous delete could have targeted the replacement
            # if the create reply lagged. Only a fresh read can resolve it.
            assert informer.get_if_synced("foo") is None
            assert informer.list_if_synced() is None
            informer.observe_live_get("foo", replacement, informer.write_sequence)
        assert informer.get_if_synced("foo") is replacement
        assert informer.list_if_synced() == [other, replacement]

    @pytest.mark.parametrize("absence", ["delete", "get", "list"])
    @pytest.mark.parametrize("reply", ["before_old_deleted", "after_old_deleted"])
    @pytest.mark.parametrize("event", ["ADDED", "MODIFIED"])
    def test_late_write_response_cannot_supersede_anonymous_absence(self, absence, reply, event):
        other = _obj("other", "unrelated")
        informer = self._synced_informer(_obj("foo", "a", uid="old"), other)
        new = _obj("foo", "c", uid="new")
        early_read = informer.write_sequence

        # A different writer deleted old. The API applied the write to new
        # before deleting it, but its reply arrived after the deletion.
        if absence == "delete":
            informer.track_delete("foo", {"kind": "Status", "status": "Success"})
        else:
            informer.track_external_write("foo")
            early_read = informer.write_sequence
            if absence == "get":
                informer.observe_live_get("foo", None, informer.write_sequence)
            else:
                informer.observe_live_list([other], informer.write_sequence, complete=True)

        if reply == "before_old_deleted":
            informer.track_write(new)
        informer._handle_event({"type": "DELETED", "object": _obj("foo", "b", uid="old")})
        if reply == "after_old_deleted":
            informer.track_write(new)
        informer._handle_event({"type": event, "object": new})
        informer.observe_live_get("foo", new, early_read)
        assert informer.get_if_synced("foo") is None
        assert informer.list_if_synced() is None
        assert informer.get_if_synced("other") is other
        assert informer._invalidation_generation == 0

        informer._handle_event({"type": "DELETED", "object": _obj("foo", "d", uid="new")})
        assert informer.list_if_synced() == [other]
        assert informer._pending_writes == {}

    def test_empty_relist_started_before_live_absence_cannot_publish_a_late_add(self):
        informer = self._synced_informer()
        informer.track_external_write("foo")
        new = _obj("foo", "created", uid="new")

        def list_fn():
            # The LIST snapshot predates both the creation and its deletion.
            informer.observe_live_get("foo", None, informer.write_sequence)
            return {"items": [], "metadata": {"resourceVersion": "snapshot"}}

        informer.list_fn = list_fn
        assert informer._full_resync()
        assert informer.list_if_synced() == []
        informer.track_write(new)
        informer._handle_event({"type": "ADDED", "object": new})
        assert informer.get_if_synced("foo") is None
        assert informer.list_if_synced() is None

    @pytest.mark.parametrize("confirmation", ["create", "get", "list"])
    def test_only_fresh_confirmation_can_clear_latest_anonymous_delete(self, confirmation):
        informer = self._synced_informer()
        new = _obj("foo", "c", uid="new")
        informer.track_delete("foo", None)
        earlier = informer.write_sequence
        informer.track_delete("foo", None)
        informer._handle_event({"type": "ADDED", "object": new})

        def confirm(seq):
            if confirmation == "create":
                informer.track_write(new, start_sequence=seq)
            elif confirmation == "get":
                informer.observe_live_get("foo", new, seq)
            else:
                informer.observe_live_list([new], seq, complete=True)

        confirm(earlier)
        assert informer.get_if_synced("foo") is None
        assert informer.list_if_synced() is None
        confirm(informer.write_sequence)
        assert informer.get_if_synced("foo") is new
        assert informer.list_if_synced() == [new]

    @pytest.mark.parametrize("old_delete", ["status", "version", "external", "untracked"])
    def test_delayed_delete_cannot_release_a_later_delete(self, old_delete):
        other = _obj("other", "unrelated")
        informer = self._synced_informer(_obj("foo", "a", uid="old"), other)
        new = _obj("foo", "c", uid="new")
        status = {"kind": "Status", "status": "Success"}
        gone = _obj("foo", "b", uid="old")
        if old_delete == "status":
            informer.track_delete("foo", status)
        elif old_delete == "version":
            informer.track_delete("foo", gone)
        elif old_delete == "external":
            informer.track_external_write("foo", expected_uid="old", confirm=lambda cr: False)
        informer.track_write(new)
        read_seq = informer.write_sequence
        informer.track_delete("foo", status)

        if old_delete != "status":
            # A delayed GET cannot confirm a later delete, nor can a filtered LIST miss.
            informer.observe_live_get("foo", new, read_seq)
            informer.observe_live_list([], informer.write_sequence, complete=False)
        informer._handle_event({"type": "DELETED", "object": gone})
        assert informer.list_if_synced() is None
        informer._handle_event({"type": "ADDED", "object": new})
        assert informer.get_if_synced("foo") is None
        assert informer.list_if_synced() is None
        assert informer.get_if_synced("other") is other
        informer._handle_event({"type": "DELETED", "object": _obj("foo", "d", uid="new")})
        assert informer.list_if_synced() == [other]
        assert informer._pending_writes == {}
        assert informer._invalidation_generation == 0

    @pytest.mark.parametrize("absence", ["get", "list"])
    def test_live_absence_preserves_each_same_name_delete(self, absence):
        informer = self._synced_informer(_obj("foo", "a", uid="old"))
        new = _obj("foo", "c", uid="new")
        informer.track_external_write("foo")
        informer.track_write(new)
        informer.track_external_write("foo")
        if absence == "get":
            informer.observe_live_get("foo", None, informer.write_sequence)
        else:
            informer.observe_live_list([], informer.write_sequence, complete=True)

        informer._handle_event({"type": "DELETED", "object": _obj("foo", "b", uid="old")})
        assert informer.list_if_synced() is None
        informer._handle_event({"type": "ADDED", "object": new})
        assert informer.get_if_synced("foo") is None
        assert informer.list_if_synced() is None
        informer._handle_event({"type": "DELETED", "object": _obj("foo", "d", uid="new")})
        assert informer.list_if_synced() == []

    @pytest.mark.parametrize("earlier_read", ["get", "resync"])
    def test_live_absence_cannot_be_reversed_by_an_earlier_read(self, earlier_read):
        old = _obj("foo", "a")
        informer = self._synced_informer(old)
        informer.track_external_write("foo")
        read_seq = informer.write_sequence

        def list_fn():
            informer.observe_live_get("foo", None, read_seq)
            return {"items": [old], "metadata": {"resourceVersion": "snapshot"}}

        if earlier_read == "resync":
            informer.list_fn = list_fn
            assert informer._full_resync()
        else:
            informer.observe_live_get("foo", None, read_seq)
            informer.observe_live_get("foo", old, read_seq)
        assert informer.get_if_synced("foo") is None
        assert informer.list_if_synced() is None
        informer._handle_event({"type": "DELETED", "object": _obj("foo", "b")})
        assert informer.list_if_synced() == []

    @pytest.mark.parametrize("snapshot", ["old", "new", "absent"])
    def test_delete_resync_only_clears_writes_covered_by_the_snapshot(self, snapshot):
        old = _obj("foo", "a", uid="old")
        new = _obj("foo", "c", uid="new")
        informer = self._synced_informer(old)

        def recreate():
            informer.track_delete("foo", None)
            informer.track_write(new)

        if snapshot != "old":
            recreate()
        if snapshot == "absent":
            informer.track_delete("foo", None)

        def list_fn():
            if snapshot == "old":
                recreate()
            if snapshot != "absent":
                informer.track_delete("foo", None)
            items = {"old": [old], "new": [new], "absent": []}[snapshot]
            return {"items": items, "metadata": {"resourceVersion": "snapshot"}}

        informer.list_fn = list_fn
        assert informer._full_resync()
        if snapshot == "old":
            informer._handle_event({"type": "DELETED", "object": _obj("foo", "b", uid="old")})
            informer._handle_event({"type": "ADDED", "object": new})
        if snapshot != "absent":
            assert informer.get_if_synced("foo") is None
            assert informer.list_if_synced() is None
            informer._handle_event({"type": "DELETED", "object": _obj("foo", "d", uid="new")})
        assert informer._pending_writes == {}
        assert informer.list_if_synced() == []

    @pytest.mark.parametrize("identity", ["metadata", "details"])
    def test_repeated_delete_with_uid_only_matches_that_uid(self, identity):
        informer = self._synced_informer(_obj("foo", "a", uid="old"))
        response = {identity: {"name": "foo", "uid": "new"}}
        informer.track_delete("foo", response)
        informer.track_delete("foo", response)
        informer._handle_event({"type": "DELETED", "object": _obj("foo", "b", uid="old")})
        assert informer.list_if_synced() == []
        informer._handle_event({"type": "ADDED", "object": _obj("foo", "c", uid="new")})
        assert informer.list_if_synced() is None
        informer._handle_event({"type": "DELETED", "object": _obj("foo", "d", uid="new")})
        assert informer._pending_writes == {}
        informer.track_delete("foo", response)  # RPC returned after its WATCH event.
        assert informer._pending_writes == {}

    @pytest.mark.parametrize("recovery", ["get", "list", "resync"])
    def test_ambiguous_duplicate_delete_recovers_on_authoritative_read(self, recovery):
        informer = self._synced_informer(_obj("foo", "a"))
        informer.track_delete("foo", None)
        informer.track_delete("foo", None)
        informer._handle_event({"type": "DELETED", "object": _obj("foo", "b")})
        assert informer.list_if_synced() == []
        new = _obj("foo", "c")
        informer._handle_event({"type": "ADDED", "object": new})
        assert informer.get_if_synced("foo") is None
        assert informer.list_if_synced() is None
        if recovery == "get":
            informer.observe_live_get("foo", new, informer.write_sequence)
        elif recovery == "list":
            informer.observe_live_list([new], informer.write_sequence, complete=True)
        else:
            informer.list_fn = lambda: {"items": [new], "metadata": {"resourceVersion": "d"}}
            assert informer._full_resync()
        assert informer.get_if_synced("foo") is new
        assert informer.list_if_synced() == [new]
        assert informer._pending_writes == {}

    def test_pending_delete_of_absent_object_does_not_block_list(self):
        informer = self._synced_informer(_obj("other", "1"))
        informer._handle_event({"type": "ADDED", "object": _obj("foo", "2")})
        informer._handle_event({"type": "DELETED", "object": _obj("foo", "3")})

        informer.track_delete("foo", None)

        assert informer.get_if_synced("foo") is None
        assert informer.list_if_synced() == [_obj("other", "1")]

        # A same-name object that shows up before the next LIST is not served.
        informer._handle_event({"type": "ADDED", "object": _obj("foo", "4")})
        assert informer.get_if_synced("foo") is None
        assert informer.list_if_synced() is None

    def test_anonymous_delete_with_untracked_recreation_needs_live_confirmation(self):
        informer = self._synced_informer(_obj("foo", "a", uid="old"))
        # A different writer removed old and created new. Only delete(new) is local.
        informer.track_delete("foo", None)
        informer._handle_event({"type": "DELETED", "object": _obj("foo", "b", uid="old")})
        assert informer.list_if_synced() == []
        informer._handle_event({"type": "ADDED", "object": _obj("foo", "c", uid="new")})
        assert informer.get_if_synced("foo") is None
        assert informer.list_if_synced() is None
        informer._handle_event({"type": "DELETED", "object": _obj("foo", "d", uid="new")})
        assert informer.list_if_synced() == []
        assert informer._pending_writes == {}

    @pytest.mark.parametrize("uid", ["", "foo-uid"])
    def test_delete_returning_object_is_confirmed_by_resource_version(self, uid):
        informer = self._synced_informer(_obj("foo", "1"))
        terminating = _obj("foo", "2", uid=uid)
        terminating["metadata"]["deletionTimestamp"] = "2026-10-09T07:00:00Z"

        informer.track_delete("foo", terminating)
        assert informer.get_if_synced("foo") is None

        informer._handle_event({"type": "MODIFIED", "object": terminating})
        assert informer.get_if_synced("foo") is terminating

    @pytest.mark.parametrize("response", [None, {"kind": "Status"}, {"metadata": {"name": "foo"}}])
    def test_unidentifiable_write_response_invalidates_whole_cache(self, response):
        informer = self._synced_informer(_obj("foo", "1"))

        informer.track_write(response)

        assert informer.list_if_synced() is None
        assert informer._invalidation_generation == 1

    def test_list_started_after_write_clears_it(self):
        list_fn = MagicMock(return_value={"metadata": {"resourceVersion": "42"}, "items": [_obj("foo", "1")]})
        informer = _make_informer(list_fn=list_fn)
        assert informer._full_resync() is True
        informer.track_write(_obj("foo", "2"))
        informer.track_delete("gone", None)
        list_fn.return_value = {
            "metadata": {"resourceVersion": "50"},
            "items": [_obj("foo", "3")],
        }

        assert informer._full_resync() is True

        assert informer._pending_writes == {}
        assert informer.get_if_synced("foo") == _obj("foo", "3")

    def test_write_returning_during_list_stays_pending_unless_snapshot_shows_it(self):
        list_started = threading.Event()
        release_list = threading.Event()
        snapshot = {
            "metadata": {"resourceVersion": "50"},
            "items": [_obj("foo", "2"), _obj("bar", "1")],
        }

        def list_fn():
            list_started.set()
            assert release_list.wait(timeout=2)
            return snapshot

        informer = _make_informer(list_fn=list_fn)
        result = []
        thread = threading.Thread(target=lambda: result.append(informer._full_resync()))

        thread.start()
        assert list_started.wait(timeout=2)
        informer.track_write(_obj("foo", "2"))
        informer.track_write(_obj("bar", "2"))
        release_list.set()
        thread.join(timeout=2)

        assert result == [True]
        assert informer.get_if_synced("foo") == _obj("foo", "2")
        assert informer.get_if_synced("bar") is None
        assert informer.list_if_synced() is None

        informer._handle_event({"type": "MODIFIED", "object": _obj("bar", "2")})
        assert informer.get_if_synced("bar") == _obj("bar", "2")
        assert informer.list_if_synced() is not None

    def test_steady_confirmed_writes_do_not_trigger_relist(self):
        """Writes confirmed by WATCH keep the cache published without a LIST."""
        list_fn = MagicMock(return_value=_list_response("foo", "other"))
        informer = WorkloadInformer(
            list_fn=list_fn,
            enable_watch=True,
            resync_period_seconds=300,
            watch_timeout_seconds=1,
        )
        streams = []
        published = []
        fake_watch = MagicMock()

        def stream(*args, **kwargs):
            streams.append(kwargs["resource_version"])
            resource_version = f"w{len(streams)}"
            try:
                informer.track_write(_obj("foo", resource_version))
                published.append(informer.get_if_synced("other") is not None)
                yield {"type": "MODIFIED", "object": _obj("foo", resource_version)}
                published.append(informer.list_if_synced() is not None)
            except Exception:
                informer.stop()
                raise
            if len(streams) == 5:
                informer.stop()

        fake_watch.stream.side_effect = stream

        with patch(
            "opensandbox_server.services.k8s.informer.watch.Watch",
            return_value=fake_watch,
        ):
            informer._run()

        assert list_fn.call_count == 1
        assert streams == ["42", "w1", "w2", "w3", "w4"]
        assert all(published)

    def test_external_write_hides_only_target_object_until_confirm_matches(self):
        other = _obj("other", "1")
        initial = {"metadata": {"name": "foo", "resourceVersion": "1", "uid": "u1", "generation": 1}}
        informer = self._synced_informer(initial, other)

        informer.track_external_write(
            "foo",
            confirm=lambda cr: cr["metadata"].get("uid") == "u1"
            and cr["metadata"].get("generation", 0) >= 2,
        )

        assert informer.get_if_synced("foo") is None
        assert informer.get_if_synced("other") is other
        assert informer.list_if_synced() is None
        assert informer._has_synced is True
        assert informer._invalidation_generation == 0

        # A watch event that does not yet satisfy confirm keeps foo pending.
        stale_gen = {"metadata": {"name": "foo", "resourceVersion": "2", "uid": "u1", "generation": 1}}
        informer._handle_event({"type": "MODIFIED", "object": stale_gen})
        assert informer.get_if_synced("foo") is None
        assert informer.get_if_synced("other") is other

        confirmed = {"metadata": {"name": "foo", "resourceVersion": "3", "uid": "u1", "generation": 2}}
        informer._handle_event({"type": "MODIFIED", "object": confirmed})
        assert informer.get_if_synced("foo") is confirmed
        assert informer.list_if_synced() is not None

    def test_external_write_already_confirmed_in_cache_does_not_block(self):
        cached = {"metadata": {"name": "foo", "resourceVersion": "3", "uid": "u1", "generation": 2}}
        informer = self._synced_informer(cached)

        informer.track_external_write(
            "foo",
            confirm=lambda cr: cr["metadata"].get("uid") == "u1"
            and cr["metadata"].get("generation", 0) >= 2,
        )

        assert informer.get_if_synced("foo") is cached
        assert informer.list_if_synced() == [cached]
        assert informer._pending_writes == {}

    def test_early_external_delete_does_not_mask_a_pending_recreate(self):
        informer = self._synced_informer(_obj("foo", "old"))
        informer._handle_event({"type": "DELETED", "object": _obj("foo", "gone")})
        informer.track_external_write("foo", confirm=lambda cr: cr["metadata"]["uid"] == "new")
        informer.track_external_write("foo", pre_delete_resource_version="old")

        assert informer.list_if_synced() is None
        recreated = _obj("foo", "recreated")
        recreated["metadata"]["uid"] = "new"
        informer._handle_event({"type": "ADDED", "object": recreated})
        assert informer.list_if_synced() == [recreated]

    def test_absence_cannot_confirm_external_delete_of_unseen_version(self):
        informer = self._synced_informer(_obj("foo", "old"))
        informer._handle_event({"type": "DELETED", "object": _obj("foo", "gone")})
        # A live GET found a new object before its ADDED event reached the cache.
        informer.track_external_write("foo", expected_uid="u2", pre_delete_resource_version="new")

        assert informer.list_if_synced() is None
        informer._handle_event({"type": "ADDED", "object": _obj("foo", "new", uid="u2")})
        assert informer.get_if_synced("foo") is None
        informer._handle_event({"type": "DELETED", "object": _obj("foo", "deleted", uid="u2")})
        assert informer.list_if_synced() == []

    @pytest.mark.parametrize("register_delete", ["before", "between", "after"])
    def test_recreation_confirms_only_the_deleted_uid(self, register_delete):
        other = _obj("other", "1")
        old = _obj("foo", "original", uid="old")
        new = _obj("foo", "created", uid="new")
        informer = self._synced_informer(old, other)

        def track_delete():
            informer.track_external_write(
                "foo",
                expected_uid="old",
                pre_delete_resource_version="original",
                confirm=lambda cr: bool(cr["metadata"].get("deletionTimestamp")),
            )

        if register_delete == "before":
            track_delete()
        informer.track_external_write("foo", expected_uid="new", confirm=lambda cr: True)
        informer.track_external_write("foo", expected_uid="new", confirm=lambda cr: "ready" in cr)
        informer._handle_event({"type": "DELETED", "object": _obj("foo", "gone", uid="old")})
        if register_delete == "between":
            track_delete()
        assert informer.list_if_synced() is None
        assert informer.get_if_synced("other") is other

        informer._handle_event({"type": "ADDED", "object": new})
        if register_delete == "after":
            track_delete()
        assert informer.get_if_synced("foo") is None
        ready = {**_obj("foo", "ready", uid="new"), "ready": True}
        informer._handle_event({"type": "MODIFIED", "object": ready})
        assert informer.list_if_synced() == [other, ready]
        assert informer._pending_writes == {}

    @pytest.mark.parametrize("live_read", ["get", "list"])
    def test_live_replacement_clears_late_delete_after_history_reset(self, live_read):
        new = _obj("foo", "2", uid="new")
        informer = self._synced_informer(new)
        informer.track_external_write(
            "foo", expected_uid="old", pre_delete_resource_version="unseen", confirm=lambda cr: False
        )
        seq = informer.write_sequence
        assert informer.list_if_synced() is None
        if live_read == "get":
            informer.observe_live_get("foo", new, seq)
        else:
            informer.observe_live_list([new], seq, complete=True)
        assert informer.get_if_synced("foo") is new
        assert informer.list_if_synced() == [new]
        assert informer._pending_writes == {}

    @pytest.mark.parametrize("live_read", ["get", "list"])
    def test_live_replacement_pins_rv_without_releasing_a_newer_write(self, live_read):
        # WATCH is behind both the deletion and the recreation.
        informer = self._synced_informer(_obj("foo", "1", uid="older"))
        informer.track_external_write(
            "foo",
            expected_uid="old",
            pre_delete_resource_version="unseen",
            confirm=lambda cr: False,
        )
        assert informer.list_if_synced() is None
        seq = informer.write_sequence
        informer.track_external_write("foo", expected_uid="new", confirm=lambda cr: "ready" in cr)
        new = _obj("foo", "2", uid="new")
        if live_read == "get":
            informer.observe_live_get("foo", new, seq)
        else:
            informer.observe_live_list([new], seq, complete=True)
        assert informer.list_if_synced() is None
        informer._handle_event({"type": "DELETED", "object": _obj("foo", "gone", uid="older")})
        assert informer.list_if_synced() is None
        informer._handle_event({"type": "ADDED", "object": new})
        assert informer.get_if_synced("foo") is None
        ready = {**_obj("foo", "3", uid="new"), "ready": True}
        informer._handle_event({"type": "MODIFIED", "object": ready})
        assert informer.list_if_synced() == [ready]

    def test_live_absence_waits_for_the_right_deleted_uid(self):
        informer = self._synced_informer(_obj("foo", "1", uid="old"))
        informer.track_external_write("foo", expected_uid="new")
        informer.observe_live_get("foo", None, informer.write_sequence)
        informer._handle_event({"type": "DELETED", "object": _obj("foo", "2", uid="old")})
        assert informer.list_if_synced() == []
        informer._handle_event({"type": "ADDED", "object": _obj("foo", "3", uid="new")})
        assert informer.list_if_synced() is None
        informer._handle_event({"type": "DELETED", "object": _obj("foo", "4", uid="new")})
        assert informer.list_if_synced() == []
        assert informer._pending_writes == {}

    def test_delete_cannot_confirm_an_unidentified_external_write(self):
        informer = self._synced_informer(_obj("foo", "1", uid="old"))
        informer.track_external_write("foo")
        informer._handle_event({"type": "DELETED", "object": _obj("foo", "2", uid="old")})
        assert informer.list_if_synced() is None
        informer.observe_live_list([], informer.write_sequence, complete=True)
        assert informer.list_if_synced() == []

    @pytest.mark.parametrize("source", ["added", "relist"])
    def test_replacement_supersedes_only_previously_cached_uid(self, source):
        old = _obj("foo", "1", uid="old")
        new = _obj("foo", "2", uid="new")
        informer = self._synced_informer(old)

        def record_writes():
            informer.track_external_write("foo", expected_uid="old", confirm=lambda cr: False)
            informer.track_external_write(
                "foo", expected_uid="new", confirm=lambda cr: "ready" in cr
            )

        def list_fn():
            record_writes()
            return {"metadata": {"resourceVersion": "snapshot"}, "items": [new]}

        if source == "relist":
            informer.list_fn = list_fn
            assert informer._full_resync()
        else:
            record_writes()
            informer._handle_event({"type": "ADDED", "object": new})
        assert informer.list_if_synced() is None
        ready = {**_obj("foo", "3", uid="new"), "ready": True}
        informer._handle_event({"type": "MODIFIED", "object": ready})
        assert informer.list_if_synced() == [ready]

    def test_external_write_failing_confirm_predicate_stays_pending(self):
        informer = self._synced_informer(_obj("foo", "1"), _obj("other", "1"))

        def broken(_cr):
            raise RuntimeError("malformed")

        informer.track_external_write("foo", confirm=broken)
        informer._handle_event({"type": "MODIFIED", "object": _obj("foo", "2")})

        assert informer.get_if_synced("foo") is None
        assert informer.get_if_synced("other") == _obj("other", "1")
        assert informer._has_synced is True

    def test_external_write_empty_name_falls_back_to_invalidate(self):
        informer = self._synced_informer(_obj("foo", "1"))

        informer.track_external_write("")

        assert informer.list_if_synced() is None
        assert informer._has_synced is False
        assert informer._invalidation_generation == 1

    def test_observe_live_get_promotes_external_write_without_mutating_cache(self):
        old = _obj("foo", "1")
        other = _obj("other", "1")
        informer = self._synced_informer(old, other)

        informer.track_external_write("foo")
        read_seq = informer.write_sequence
        live = _obj("foo", "2")

        informer.observe_live_get("foo", live, read_seq)
        # Cache stays LIST/WATCH-owned; foo stays bypassed until WATCH delivers rv "2".
        assert informer._cache["foo"] is old
        assert informer._resource_version == "42"
        assert informer.get_if_synced("foo") is None
        assert informer.get_if_synced("other") is other

        informer._handle_event({"type": "MODIFIED", "object": live})
        assert informer.get_if_synced("foo") is live
        assert informer.list_if_synced() is not None

    def test_observe_live_get_clears_immediately_when_watch_already_observed_rv(self):
        informer = self._synced_informer(_obj("foo", "1"))
        watched = _obj("foo", "2")
        informer._handle_event({"type": "MODIFIED", "object": watched})

        informer.track_external_write("foo")
        read_seq = informer.write_sequence
        informer.observe_live_get("foo", _obj("foo", "2"), read_seq)

        assert informer.get_if_synced("foo") is watched
        assert informer.list_if_synced() == [watched]

    def test_observe_live_get_preserves_newer_concurrent_write(self):
        informer = self._synced_informer(_obj("foo", "1"))
        informer.track_external_write("foo")
        read_seq = informer.write_sequence
        # A second write lands after the live GET started.
        informer.track_external_write("foo")

        informer.observe_live_get("foo", _obj("foo", "2"), read_seq)
        informer._handle_event({"type": "MODIFIED", "object": _obj("foo", "2")})

        # Second write is still pending.
        assert informer.get_if_synced("foo") is None

    def test_observe_live_get_404_promotes_absent_external_write_to_deleted(self):
        other = _obj("other", "1")
        informer = self._synced_informer(other)
        informer.track_external_write("gone")
        assert informer.list_if_synced() is None

        informer.observe_live_get("gone", None, informer.write_sequence)

        assert informer.get_if_synced("gone") is None
        assert informer.list_if_synced() == [other]

    def test_observe_live_list_complete_vs_filtered_promotes_external_writes(self):
        other = _obj("other", "1")
        informer = self._synced_informer(_obj("foo", "1"), other)
        informer._handle_event({"type": "MODIFIED", "object": _obj("foo", "2")})

        informer.track_external_write("foo")
        informer.track_external_write("absent")
        read_seq = informer.write_sequence

        # Filtered list promotes present items but does not assume absent items are deleted.
        informer.observe_live_list([_obj("foo", "2")], read_seq, complete=False)
        assert informer.get_if_synced("foo") == _obj("foo", "2")
        assert informer.list_if_synced() is None

        # A complete list proves absence, unblocking list_if_synced().
        informer.observe_live_list([_obj("foo", "2"), other], read_seq, complete=True)
        assert informer.list_if_synced() is not None

    def test_observe_live_get_does_not_promote_unconfirmed_external_write(self):
        old = {
            "metadata": {"name": "foo", "resourceVersion": "1", "generation": 1},
            "status": {"observedGeneration": 1, "runtime": {"state": "Paused"}},
        }
        other = _obj("other", "1")
        informer = self._synced_informer(old, other)

        informer.track_external_write(
            "foo",
            confirm=lambda cr: (cr.get("status") or {}).get("observedGeneration", 0) >= 2
            and ((cr.get("status") or {}).get("runtime") or {}).get("state") == "Resuming",
        )
        read_seq = informer.write_sequence

        spec_only = {
            "metadata": {"name": "foo", "resourceVersion": "2-spec", "generation": 2},
            "status": {"observedGeneration": 1, "runtime": {"state": "Paused"}},
        }
        informer._handle_event({"type": "MODIFIED", "object": spec_only})
        assert informer.get_if_synced("foo") is None

        # Live GET observing the intermediate spec-only CR must keep the confirm barrier.
        informer.observe_live_get("foo", spec_only, read_seq)
        assert informer.get_if_synced("foo") is None
        assert informer.list_if_synced() is None
        assert informer.get_if_synced("other") is other

        # Once a live GET observes a confirmed CR, promotion pins its resourceVersion.
        confirmed = {
            "metadata": {"name": "foo", "resourceVersion": "3-status", "generation": 2},
            "status": {"observedGeneration": 2, "runtime": {"state": "Resuming"}},
        }
        informer.observe_live_get("foo", confirmed, read_seq)
        assert informer.get_if_synced("foo") is None
        assert informer._cache["foo"] == spec_only

        informer._handle_event({"type": "MODIFIED", "object": confirmed})
        assert informer.get_if_synced("foo") == confirmed
        assert informer.list_if_synced() is not None

    def test_observe_live_get_404_promotes_confirmed_external_write_to_deleted(self):
        other = _obj("other", "1")
        informer = self._synced_informer(other)
        informer.track_external_write(
            "gone",
            confirm=lambda cr: cr["metadata"].get("generation", 0) >= 2,
        )
        assert informer.list_if_synced() is None

        informer.observe_live_get("gone", None, informer.write_sequence)

        assert informer.get_if_synced("gone") is None
        assert informer.list_if_synced() == [other]

    def test_observe_live_list_does_not_promote_unconfirmed_external_write(self):
        old = {
            "metadata": {"name": "foo", "resourceVersion": "1", "generation": 1},
            "status": {"observedGeneration": 1, "runtime": {"state": "Ready"}},
        }
        other = _obj("other", "1")
        informer = self._synced_informer(old, other)

        informer.track_external_write(
            "foo",
            confirm=lambda cr: (cr.get("status") or {}).get("observedGeneration", 0) >= 2,
        )
        read_seq = informer.write_sequence

        spec_only = {
            "metadata": {"name": "foo", "resourceVersion": "2-spec", "generation": 2},
            "status": {"observedGeneration": 1, "runtime": {"state": "Ready"}},
        }
        informer._handle_event({"type": "MODIFIED", "object": spec_only})

        # Complete list carrying the unconfirmed spec-only CR must keep the confirm barrier.
        informer.observe_live_list([spec_only, other], read_seq, complete=True)
        assert informer.get_if_synced("foo") is None
        assert informer.list_if_synced() is None

        # A confirmed item promotes to its resourceVersion.
        confirmed = {
            "metadata": {"name": "foo", "resourceVersion": "3-status", "generation": 2},
            "status": {"observedGeneration": 2, "runtime": {"state": "Pausing"}},
        }
        informer.observe_live_list([confirmed, other], read_seq, complete=True)
        assert informer.get_if_synced("foo") is None
        informer._handle_event({"type": "MODIFIED", "object": confirmed})
        assert informer.get_if_synced("foo") == confirmed
        assert informer.list_if_synced() is not None

    @pytest.mark.parametrize("live_read", ["get", "list"])
    def test_live_read_during_resync_preserves_confirmation_for_newer_snapshot(self, live_read):
        publishing = {**_obj("foo", "2-publishing"), "state": "Publishing"}
        paused = {**_obj("foo", "3-paused"), "state": "Paused"}

        def list_fn():
            # Both operations finish after the resync starts but before its snapshot.
            informer.track_external_write(
                "foo", confirm=lambda cr: cr["state"] in ("Publishing", "Paused")
            )
            if live_read == "get":
                informer.observe_live_get("foo", publishing, informer.write_sequence)
            else:
                informer.observe_live_list([publishing], informer.write_sequence, complete=True)
            return {"metadata": {"resourceVersion": "4"}, "items": [paused]}

        informer = _make_informer(list_fn=list_fn)
        assert informer._full_resync()
        # WATCH starts at the LIST cursor and will never replay "2-publishing".
        assert informer.get_if_synced("foo") is paused
        assert informer.list_if_synced() == [paused]

    def test_external_write_during_list_does_not_abort_resync(self):
        list_started = threading.Event()
        release_list = threading.Event()
        snapshot = {
            "metadata": {"resourceVersion": "50"},
            "items": [
                {"metadata": {"name": "foo", "resourceVersion": "2", "uid": "u1", "generation": 2}},
                {"metadata": {"name": "bar", "resourceVersion": "1", "uid": "u2", "generation": 1}},
            ],
        }

        def list_fn():
            list_started.set()
            assert release_list.wait(timeout=2)
            return snapshot

        informer = _make_informer(list_fn=list_fn)
        result = []
        thread = threading.Thread(target=lambda: result.append(informer._full_resync()))

        thread.start()
        assert list_started.wait(timeout=2)
        informer.track_external_write(
            "foo",
            confirm=lambda cr: cr["metadata"].get("generation", 0) >= 2,
        )
        informer.track_external_write(
            "bar",
            confirm=lambda cr: cr["metadata"].get("generation", 0) >= 2,
        )
        release_list.set()
        thread.join(timeout=2)

        assert result == [True]
        assert informer._invalidation_generation == 0
        assert informer._has_synced is True
        assert informer.get_if_synced("foo") == snapshot["items"][0]
        assert informer.get_if_synced("bar") is None

    def test_steady_external_writes_and_deletes_do_not_trigger_relist(self):
        list_fn = MagicMock(return_value=_list_response("other"))
        informer = WorkloadInformer(
            list_fn=list_fn,
            enable_watch=True,
            resync_period_seconds=300,
            watch_timeout_seconds=1,
        )
        streams = []
        other_hits = []
        fake_watch = MagicMock()

        def stream(*args, **kwargs):
            streams.append(kwargs["resource_version"])
            step = len(streams)
            name = f"fsb-{step}"
            try:
                informer.track_external_write(
                    name,
                    confirm=lambda cr, s=step: cr["metadata"].get("generation", 0) >= 1
                    and cr["metadata"].get("uid") == f"uid-{s}",
                )
                other_hits.append(informer.get_if_synced("other") is not None)
                yield {
                    "type": "ADDED",
                    "object": {
                        "metadata": {
                            "name": name,
                            "resourceVersion": f"add-{step}",
                            "uid": f"uid-{step}",
                            "generation": 1,
                        }
                    },
                }
                informer.track_delete(name, None)
                other_hits.append(informer.get_if_synced("other") is not None)
                yield {
                    "type": "DELETED",
                    "object": {
                        "metadata": {
                            "name": name,
                            "resourceVersion": f"del-{step}",
                            "uid": f"uid-{step}",
                            "generation": 1,
                        }
                    },
                }
            except Exception:
                informer.stop()
                raise
            if step == 4:
                informer.stop()

        fake_watch.stream.side_effect = stream

        with patch(
            "opensandbox_server.services.k8s.informer.watch.Watch",
            return_value=fake_watch,
        ):
            informer._run()

        assert list_fn.call_count == 1
        assert informer._invalidation_generation == 0
        assert all(other_hits)


class TestWorkloadInformerHandleEvent:
    def test_handle_added_event_inserts_object(self):
        informer = _make_informer()
        obj = {"metadata": {"name": "bar", "resourceVersion": "10"}}
        informer._handle_event({"type": "ADDED", "object": obj})
        assert informer._cache["bar"] == obj

    def test_handle_modified_event_replaces_object(self):
        informer = _make_informer()
        informer._cache["bar"] = {"metadata": {"name": "bar", "resourceVersion": "1"}}
        updated = {"metadata": {"name": "bar", "resourceVersion": "2"}}
        informer._handle_event({"type": "MODIFIED", "object": updated})
        assert informer._cache["bar"] == updated

    def test_handle_deleted_event_removes_object(self):
        informer = _make_informer()
        informer._cache["bar"] = {"metadata": {"name": "bar"}}
        informer._handle_event({"type": "DELETED", "object": {"metadata": {"name": "bar"}}})
        assert "bar" not in informer._cache

    @pytest.mark.parametrize("obj", [None, {"metadata": {}}])
    def test_handle_event_ignores_unusable_object(self, obj):
        informer = _make_informer()
        informer._handle_event({"type": "ADDED", "object": obj})
        assert informer._cache == {}

    def test_handle_event_converts_non_dict_object(self):
        """Non-dict objects are converted via to_dict() before caching."""
        informer = _make_informer()
        sdk_obj = MagicMock()
        sdk_obj.to_dict.return_value = {"metadata": {"name": "sdk-obj", "resourceVersion": "3"}}
        informer._handle_event({"type": "ADDED", "object": sdk_obj})
        assert "sdk-obj" in informer._cache

    def test_handle_event_updates_resource_version(self):
        informer = _make_informer()
        informer._handle_event({
            "type": "ADDED",
            "object": {"metadata": {"name": "foo", "resourceVersion": "77"}},
        })
        assert informer._resource_version == "77"

    def test_handle_event_uses_stream_order_for_opaque_resource_version(self):
        """The last consumed WATCH RV wins without numeric ordering."""
        informer = _make_informer()
        informer._resource_version = "200"
        informer._handle_event({
            "type": "MODIFIED",
            "object": {"metadata": {"name": "foo", "resourceVersion": "rv:abc/7"}},
        })
        assert informer._resource_version == "rv:abc/7"

    def test_handle_event_without_resource_version_requires_resync(self):
        """A cursor-less WATCH event updates internal state but unpublishes it."""
        informer = _make_informer(list_fn=MagicMock(return_value=_list_response("old")))
        assert informer._full_resync() is True
        cursor = informer._resource_version
        updated = {"metadata": {"name": "old", "value": "new"}}

        informer._handle_event({"type": "MODIFIED", "object": updated})

        assert informer._cache["old"] == updated
        assert informer._resource_version == cursor
        assert informer.list_if_synced() is None


class TestWorkloadInformerStaleness:
    def _synced_informer(self) -> WorkloadInformer:
        informer = _make_informer(
            list_fn=MagicMock(return_value=_list_response("x")),
            resync_period_seconds=300,
            watch_timeout_seconds=60,
        )
        informer._full_resync()
        return informer

    def test_cache_unavailable_once_contact_goes_stale(self):
        """A watch that stalls without raising must not leave readers on a frozen cache."""
        informer = self._synced_informer()
        assert informer.list_if_synced() is not None

        informer._last_contact_at -= informer._staleness_limit_seconds + 1
        assert informer.list_if_synced() is None

    def test_cache_available_within_staleness_limit(self):
        informer = self._synced_informer()
        informer._last_contact_at -= informer._staleness_limit_seconds - 1
        assert informer.list_if_synced() is not None

    def test_cache_unavailable_after_stop(self):
        """A stopped informer will never refresh again, however recent its last contact."""
        informer = self._synced_informer()
        informer.stop()
        assert informer.list_if_synced() is None

    def test_completed_watch_stream_refreshes_contact(self):
        """An idle watch that closes cleanly still proves the API server is reachable."""
        informer = self._synced_informer()
        informer._last_contact_at -= informer._staleness_limit_seconds + 1

        fake_watch = MagicMock()
        fake_watch.stream.return_value = iter(())
        with patch(
            "opensandbox_server.services.k8s.informer.watch.Watch",
            return_value=fake_watch,
        ):
            informer._run_watch_loop(60)

        assert informer.list_if_synced() is not None


class TestWorkloadInformerWatchResilience:
    def test_short_empty_watches_back_off_until_progress_or_normal_timeout(self):
        list_fn = MagicMock(return_value=_list_response("sandbox"))
        informer = _make_informer(list_fn=list_fn, enable_watch=True)
        clock = [0.0]
        waits = []
        versions = []
        fake_watch = MagicMock()

        outcomes = iter(["empty"] * 7 + ["event", "empty", "timeout", "empty", "stop"])

        def stream(*args, **kwargs):
            versions.append(kwargs["resource_version"])
            outcome = next(outcomes, "stop")
            if outcome == "event":
                obj = {"metadata": {"name": "sandbox", "resourceVersion": "43"}}
                return iter([{"type": "MODIFIED", "object": obj}])
            if outcome == "timeout":
                clock[0] += kwargs["timeout_seconds"]
            if outcome == "stop":
                informer.stop()
            return iter(())

        fake_watch.stream.side_effect = stream
        with (
            patch("time.monotonic", side_effect=lambda: clock[0]),
            patch("opensandbox_server.services.k8s.informer.watch.Watch", return_value=fake_watch),
            patch.object(informer._stop_event, "wait", side_effect=waits.append),
        ):
            informer._run()

        assert waits == [1, 2, 4, 8, 16, 30, 30, 1, 1]
        assert versions == ["42"] * 8 + ["43"] * 4
        list_fn.assert_called_once()

    def test_short_watch_backoff_respects_resync_and_stop(self):
        list_fn = MagicMock(return_value=_list_response("sandbox"))
        informer = _make_informer(list_fn=list_fn, enable_watch=True, resync_period_seconds=4)
        clock = [0.0]
        waits = []
        fake_watch = MagicMock()

        def wait(delay):
            waits.append(delay)
            clock[0] += delay
            if len(waits) == 4:
                informer.stop()

        def stream(*args, **kwargs):
            if fake_watch.stream.call_count > 4:
                pytest.fail("unexpected watch after stop")
            return iter(())

        fake_watch.stream.side_effect = stream
        with (
            patch("time.monotonic", side_effect=lambda: clock[0]),
            patch("opensandbox_server.services.k8s.informer.watch.Watch", return_value=fake_watch),
            patch.object(informer._stop_event, "wait", side_effect=wait),
        ):
            informer._run()

        assert waits == [1, 2, 1, 1]
        assert list_fn.call_count == 2

    def test_watch_stream_sets_client_side_request_timeout(self):
        """A client read timeout is passed, above the server-side watch timeout."""
        informer = _make_informer()
        fake_watch = MagicMock()
        fake_watch.stream.return_value = iter(())

        with patch(
            "opensandbox_server.services.k8s.informer.watch.Watch",
            return_value=fake_watch,
        ):
            informer._run_watch_loop(60)

        kwargs = fake_watch.stream.call_args.kwargs
        connect_timeout, read_timeout = kwargs["_request_timeout"]
        assert connect_timeout > 0
        assert read_timeout > kwargs["timeout_seconds"]

    def test_raising_watch_stream_does_not_refresh_contact(self):
        """A stream that raises proves nothing about reachability.

        This is the live error path: the client raises ApiException(410) rather
        than yielding an ERROR event, and _run's handler then forces a relist.
        """
        informer = _make_informer(
            list_fn=MagicMock(return_value=_list_response("x")),
            resync_period_seconds=300,
            watch_timeout_seconds=60,
        )
        informer._full_resync()
        informer._last_contact_at -= informer._staleness_limit_seconds + 1

        fake_watch = MagicMock()
        fake_watch.stream.side_effect = ApiException(status=410)

        with patch(
            "opensandbox_server.services.k8s.informer.watch.Watch",
            return_value=fake_watch,
        ):
            with pytest.raises(ApiException):
                informer._run_watch_loop(60)

        assert informer.list_if_synced() is None


class TestWorkloadInformerStartStop:
    def test_start_launches_daemon_thread(self):
        list_fn = MagicMock(return_value={"items": [], "metadata": {}})
        informer = WorkloadInformer(list_fn=list_fn, enable_watch=False,
                                    resync_period_seconds=9999,
                                    thread_name="informer-foos-default")
        informer.start()
        assert informer._thread is not None
        assert informer._thread.is_alive()
        assert informer._thread.name == "informer-foos-default"
        informer.stop()

    def test_start_is_idempotent(self):
        list_fn = MagicMock(return_value={"items": [], "metadata": {}})
        informer = WorkloadInformer(list_fn=list_fn, enable_watch=False,
                                    resync_period_seconds=9999)
        informer.start()
        first_thread = informer._thread
        informer.start()
        assert informer._thread is first_thread
        informer.stop()

    def test_stop_signals_stop_event(self):
        informer = _make_informer()
        informer.stop()
        assert informer._stop_event.is_set()

    def test_stopped_informer_cannot_be_restarted(self):
        informer = _make_informer()
        informer.stop()

        informer.start()

        assert informer._thread is None

    def test_resync_conflicts_use_bounded_backoff_before_recovery(self):
        """Repeated invalidation conflicts wait instead of spinning."""
        informer = _make_informer(enable_watch=True)
        informer._full_resync = MagicMock(side_effect=[False, False, True])
        waits = []
        informer._stop_event.wait = MagicMock(side_effect=lambda timeout: waits.append(timeout))

        def stop_after_watch(_timeout_seconds):
            informer.stop()

        informer._run_watch_loop = MagicMock(side_effect=stop_after_watch)

        informer._run()

        assert waits == [1.0, 2.0]
        assert informer._full_resync.call_count == 3
        informer._run_watch_loop.assert_called_once()

    def test_resync_build_error_backs_off_then_recovers(self):
        list_fn = MagicMock(
            side_effect=[
                {"metadata": {"resourceVersion": "bad"}, "items": [None]},
                _list_response("recovered"),
            ]
        )
        informer = _make_informer(list_fn=list_fn, enable_watch=True)
        waits = []
        informer._stop_event.wait = MagicMock(side_effect=lambda timeout: waits.append(timeout))
        informer._run_watch_loop = MagicMock(side_effect=lambda _timeout: informer.stop())

        informer._run()

        assert waits == [1.0]
        assert list_fn.call_count == 2
        assert "recovered" in informer._cache
        assert informer._resource_version == "42"
        informer._run_watch_loop.assert_called_once()

    def test_stop_interrupts_resync_conflict_backoff(self):
        """The conflict wait uses the stop event and exits without another LIST."""
        informer = _make_informer(enable_watch=True)
        informer._full_resync = MagicMock(return_value=False)

        def stop_during_wait(_timeout):
            informer.stop()
            return True

        informer._stop_event.wait = MagicMock(side_effect=stop_during_wait)

        informer._run()

        informer._stop_event.wait.assert_called_once_with(1.0)
        informer._full_resync.assert_called_once_with()

    def test_missing_resource_warns_once_and_keeps_retrying(self):
        """A resource the API server does not serve (CRD not installed) is
        reported once without a traceback, then retried quietly."""
        list_fn = MagicMock(
            side_effect=[
                ApiException(status=404),
                ApiException(status=404),
                ApiException(status=404),
                _list_response("installed-later"),
            ]
        )
        informer = _make_informer(
            list_fn=list_fn, enable_watch=True, thread_name="informer-foos-default"
        )
        waits = []
        informer._stop_event.wait = MagicMock(side_effect=lambda timeout: waits.append(timeout))
        informer._run_watch_loop = MagicMock(side_effect=lambda _timeout: informer.stop())

        with patch("opensandbox_server.services.k8s.informer.logger") as log:
            informer._run()

        log.warning.assert_called_once()
        message = log.warning.call_args.args[0]
        assert "informer-foos-default" in message
        assert "404" in message
        assert "exc_info" not in log.warning.call_args.kwargs
        assert log.debug.call_count == 2
        assert waits == [1.0, 2.0, 4.0]
        assert "installed-later" in informer._cache

    def test_missing_resource_warns_again_after_it_was_served(self):
        list_fn = MagicMock(
            side_effect=[
                ApiException(status=404),
                _list_response("a"),
                ApiException(status=404),
                _list_response("a"),
            ]
        )
        informer = _make_informer(list_fn=list_fn, enable_watch=True)
        informer._stop_event.wait = MagicMock()
        watch_runs = []

        def watch_once_then_stop(_timeout):
            watch_runs.append(_timeout)
            if len(watch_runs) == 1:
                informer._has_synced = False  # force a fresh LIST
            else:
                informer.stop()

        informer._run_watch_loop = MagicMock(side_effect=watch_once_then_stop)

        with patch("opensandbox_server.services.k8s.informer.logger") as log:
            informer._run()

        assert log.warning.call_count == 2
        log.debug.assert_not_called()

    def test_other_api_errors_warn_with_traceback_every_time(self):
        list_fn = MagicMock(
            side_effect=[
                ApiException(status=500),
                ApiException(status=500),
                _list_response("a"),
            ]
        )
        informer = _make_informer(
            list_fn=list_fn, enable_watch=True, thread_name="informer-foos-default"
        )
        informer._stop_event.wait = MagicMock()
        informer._run_watch_loop = MagicMock(side_effect=lambda _timeout: informer.stop())

        with patch("opensandbox_server.services.k8s.informer.logger") as log:
            informer._run()

        assert log.warning.call_count == 2
        for call in log.warning.call_args_list:
            assert "informer-foos-default" in call.args[0]
            assert call.kwargs.get("exc_info") is True

    def test_poll_mode_resets_has_synced_after_wait(self):
        """In poll mode (enable_watch=False), _has_synced is reset after each wait so the
        cache is refreshed on the next loop iteration."""
        call_count = 0

        def list_fn():
            nonlocal call_count
            call_count += 1
            return {"items": [], "metadata": {"resourceVersion": str(call_count)}}

        informer = WorkloadInformer(
            list_fn=list_fn,
            enable_watch=False,
            resync_period_seconds=0,  # no wait, loop immediately
        )
        informer.start()

        # Give the thread time to execute at least two full loops
        deadline = time.monotonic() + 2.0
        while call_count < 2 and time.monotonic() < deadline:
            time.sleep(0.01)

        informer.stop()
        assert call_count >= 2, "list_fn should be called more than once in poll mode"

    def test_watch_mode_full_resyncs_after_period(self):
        list_fn = MagicMock(
            side_effect=[
                _list_response("stale"),
                _list_response("fresh"),
            ]
        )
        informer = WorkloadInformer(
            list_fn=list_fn,
            enable_watch=True,
            resync_period_seconds=5,
            watch_timeout_seconds=60,
        )
        clock = [0.0]
        watch_timeouts = []
        fake_watch = MagicMock()

        def stream(*args, **kwargs):
            watch_timeouts.append(kwargs["timeout_seconds"])
            clock[0] += kwargs["timeout_seconds"]
            if len(watch_timeouts) == 2:
                informer.stop()
            return iter(())

        fake_watch.stream.side_effect = stream

        with (
            patch("time.monotonic", side_effect=lambda: clock[0]),
            patch(
                "opensandbox_server.services.k8s.informer.watch.Watch",
                return_value=fake_watch,
            ),
        ):
            informer._run()

        assert watch_timeouts == [5, 5]
        assert list_fn.call_count == 2
        assert "stale" not in informer._cache
        assert "fresh" in informer._cache

    def test_watch_mode_does_not_resync_before_period(self):
        list_fn = MagicMock(return_value=_list_response("sandbox"))
        informer = WorkloadInformer(
            list_fn=list_fn,
            enable_watch=True,
            resync_period_seconds=5,
            watch_timeout_seconds=2,
        )
        clock = [0.0]
        list_counts = []
        watch_timeouts = []
        fake_watch = MagicMock()

        def stream(*args, **kwargs):
            watch_timeouts.append(kwargs["timeout_seconds"])
            list_counts.append(list_fn.call_count)
            clock[0] += kwargs["timeout_seconds"]
            if len(watch_timeouts) == 4:
                informer.stop()
            return iter(())

        fake_watch.stream.side_effect = stream

        with (
            patch("time.monotonic", side_effect=lambda: clock[0]),
            patch(
                "opensandbox_server.services.k8s.informer.watch.Watch",
                return_value=fake_watch,
            ),
        ):
            informer._run()

        assert watch_timeouts == [2, 2, 1, 2]
        assert list_counts == [1, 1, 1, 2]


class TestWorkloadInformerEventHandlers:
    def test_late_handler_receives_resync_events(self):
        list_fn = MagicMock(return_value=_list_response("snap-1"))
        informer = _make_informer(list_fn=list_fn)

        events = []
        informer.add_event_handler(lambda event_type, obj: events.append((event_type, obj)))
        informer._full_resync()

        assert [event_type for event_type, _ in events] == ["SYNC"]
        assert events[0][1]["metadata"]["name"] == "snap-1"

    def test_constructor_and_late_handlers_both_fire(self):
        primary = []
        late = []
        informer = WorkloadInformer(
            list_fn=MagicMock(return_value=_list_response("snap-1")),
            enable_watch=False,
            event_handler=lambda event_type, obj: primary.append(event_type),
        )
        informer.add_event_handler(lambda event_type, obj: late.append(event_type))

        informer._dispatch_event("MODIFIED", {"metadata": {"name": "snap-1"}})

        assert primary == ["MODIFIED"]
        assert late == ["MODIFIED"]

    def test_add_event_handler_ignores_none(self):
        informer = _make_informer()
        informer.add_event_handler(None)
        assert informer._event_handlers == []

    def test_add_event_handler_is_idempotent(self):
        informer = _make_informer()
        handler = lambda event_type, obj: None  # noqa: E731
        informer.add_event_handler(handler)
        informer.add_event_handler(handler)
        assert informer._event_handlers == [handler]

    def test_handler_failure_does_not_block_other_handlers(self):
        informer = _make_informer()

        seen = []
        def bad(event_type, obj):
            raise RuntimeError("boom")

        informer.add_event_handler(bad)
        informer.add_event_handler(lambda event_type, obj: seen.append(event_type))
        informer._dispatch_event("ADDED", {"metadata": {"name": "snap-1"}})

        assert seen == ["ADDED"]


@pytest.mark.parametrize("event_type", ["ADDED", "MODIFIED", "DELETED", "SYNC"])
def test_named_subscriptions_are_isolated_and_removable(event_type):
    informer = _make_informer(list_fn=MagicMock(return_value=_list_response("alpha")))
    alpha, beta, second_alpha = MagicMock(), MagicMock(), MagicMock()
    unsubscribe = informer.subscribe(["alpha", "alpha"], alpha)
    remove_second = informer.subscribe(["alpha"], second_alpha)
    remove_beta = informer.subscribe(["beta"], beta)

    def dispatch():
        if event_type == "SYNC":
            informer._full_resync()
        else:
            informer._handle_event({
                "type": event_type,
                "object": {"metadata": {"name": "alpha", "resourceVersion": "2"}},
            })

    dispatch()
    assert alpha.call_count == 1
    assert second_alpha.call_count == 1
    assert alpha.call_args.args[0] == event_type
    assert alpha.call_args.args[1]["metadata"]["name"] == "alpha"
    beta.assert_not_called()
    unsubscribe()
    unsubscribe()
    dispatch()
    assert alpha.call_count == 1
    assert second_alpha.call_count == 2
    remove_second()
    remove_beta()
    assert informer._subscribers == {}


def test_subscriber_can_read_updated_cache_and_unregister():
    informer = _make_informer(list_fn=MagicMock(return_value=_list_response("alpha")))
    informer._full_resync()
    observed = []

    def callback(event_type, obj):
        observed.append(informer.get_if_synced("alpha"))
        unsubscribe()

    unsubscribe = informer.subscribe(["alpha"], callback)
    obj = {"metadata": {"name": "alpha", "resourceVersion": "2"}}
    informer._handle_event({"type": "MODIFIED", "object": obj})
    assert observed == [obj]
    assert informer._subscribers == {}


def test_subscriber_failure_does_not_block_other_waiters():
    informer = _make_informer()
    informer.subscribe(["alpha"], MagicMock(side_effect=RuntimeError("closed loop")))
    callback = MagicMock()
    informer.subscribe(["alpha"], callback)
    informer._handle_event({
        "type": "MODIFIED",
        "object": {"metadata": {"name": "alpha", "resourceVersion": "2"}},
    })
    callback.assert_called_once_with("MODIFIED", {"metadata": {"name": "alpha", "resourceVersion": "2"}})


def test_subscriber_receives_object_while_cache_is_invalid():
    informer = _make_informer(list_fn=MagicMock(return_value=_list_response("alpha")))
    informer._full_resync()
    informer.invalidate()
    callback = MagicMock()
    informer.subscribe(["alpha"], callback)
    obj = {"metadata": {"name": "alpha", "uid": "uid-1", "resourceVersion": "2"}}
    informer._handle_event({"type": "MODIFIED", "object": obj})
    callback.assert_called_once_with("MODIFIED", obj)
    assert informer.get_if_synced("alpha") is None


def test_get_immutable_if_synced_allows_same_uid_non_delete_pending_writes_only():
    informer = _make_informer(list_fn=MagicMock(return_value={"metadata": {"resourceVersion": "1"}, "items": []}))
    assert informer._full_resync() is True

    spec_only = {
        "metadata": {
            "name": "fsb-1",
            "uid": "uid-1",
            "generation": 1,
            "resourceVersion": "2",
            "annotations": {"opensandbox.io/secure-access": "v1:k"},
        },
        "spec": {"actionBindings": [{"handler": "runtime-init", "input": "{}"}]},
    }
    # WATCH delivers ADDED (spec-only) before CreateSandbox finishes and installs /status barrier.
    informer._handle_event({"type": "ADDED", "object": spec_only})
    informer.track_external_write(
        "fsb-1",
        expected_uid="uid-1",
        confirm=lambda cr: ((cr.get("status") or {}).get("runtime") or {}).get("state") == "Ready",
        preserves_immutable=True,
    )
    assert informer.get_if_synced("fsb-1") is None
    assert informer.get_immutable_if_synced("fsb-1") == spec_only

    # Direct K8s annotation patch (e.g. idlePolicy) on the same UID also preserves immutable reads.
    patched = {
        "metadata": {
            "name": "fsb-1",
            "uid": "uid-1",
            "generation": 1,
            "resourceVersion": "3",
        }
    }
    informer.track_write(patched)
    assert informer.get_if_synced("fsb-1") is None
    assert informer.get_immutable_if_synced("fsb-1") == spec_only

    # Same-name write for a replacement UID must fail closed until WATCH delivers the replacement.
    informer.track_write(
        {"metadata": {"name": "fsb-1", "uid": "uid-2", "resourceVersion": "4"}}
    )
    assert informer.get_immutable_if_synced("fsb-1") is None

    # Resync to a clean uid-2 object, then verify delete / live-404 / anonymous delete fail closed.
    replacement = {
        "metadata": {"name": "fsb-1", "uid": "uid-2", "generation": 1, "resourceVersion": "5"},
        "spec": {},
    }
    informer.list_fn = MagicMock(
        return_value={"metadata": {"resourceVersion": "5"}, "items": [replacement]}
    )
    assert informer._full_resync() is True
    assert informer.get_immutable_if_synced("fsb-1") == replacement

    # Pending delete (preserves_immutable=False) blocks get_immutable_if_synced.
    informer.track_external_write(
        "fsb-1",
        expected_uid="uid-2",
        confirm=lambda cr: bool((cr.get("metadata") or {}).get("deletionTimestamp")),
    )
    assert informer.get_immutable_if_synced("fsb-1") is None


def test_get_immutable_if_synced_preserves_live_404_and_replacement_barriers_for_pending_rvs():
    initial = {
        "metadata": {"name": "fsb-1", "uid": "uid-1", "generation": 1, "resourceVersion": "1"},
        "spec": {"actionBindings": [{"handler": "runtime-init", "input": "{}"}]},
    }
    informer = _make_informer(
        list_fn=MagicMock(
            return_value={"metadata": {"resourceVersion": "1"}, "items": [initial]}
        )
    )
    assert informer._full_resync() is True

    seq_before_write = informer.write_sequence
    patched = {
        "metadata": {"name": "fsb-1", "uid": "uid-1", "generation": 1, "resourceVersion": "2"},
        "spec": initial["spec"],
    }
    informer.track_write(patched)
    assert informer.get_if_synced("fsb-1") is None
    assert informer.get_immutable_if_synced("fsb-1") == initial

    # An older in-flight 404 started before track_write must not clobber the write.
    informer.observe_live_get("fsb-1", None, seq_before_write)
    assert informer.get_immutable_if_synced("fsb-1") == initial

    # A live 404 started after track_write must block cached immutable reads even if
    # WATCH subsequently delivers the delayed MODIFIED("2") before DELETED.
    informer.observe_live_get("fsb-1", None, informer.write_sequence)
    assert informer.get_if_synced("fsb-1") is None
    assert informer.get_immutable_if_synced("fsb-1") is None

    informer._handle_event({"type": "MODIFIED", "object": patched})
    assert informer.get_if_synced("fsb-1") is None
    assert informer.get_immutable_if_synced("fsb-1") is None

    informer._handle_event(
        {
            "type": "DELETED",
            "object": {
                "metadata": {"name": "fsb-1", "uid": "uid-1", "resourceVersion": "3"}
            },
        }
    )
    assert "fsb-1" not in informer._pending_writes
    assert "fsb-1" not in informer._pending_immutable_uids

    # Promoted external write (concrete RV token) absent from a complete live LIST
    # also installs an absence barrier.
    fsb2 = {
        "metadata": {"name": "fsb-2", "uid": "uid-2", "generation": 1, "resourceVersion": "10"},
        "spec": {},
    }
    informer._handle_event({"type": "ADDED", "object": fsb2})
    informer.track_external_write("fsb-2", expected_uid="uid-2", preserves_immutable=True)
    informer.observe_live_get(
        "fsb-2",
        {"metadata": {"name": "fsb-2", "uid": "uid-2", "generation": 2, "resourceVersion": "11"}},
        informer.write_sequence,
    )
    assert list(informer._pending_writes["fsb-2"]) == ["11"]
    assert informer.get_immutable_if_synced("fsb-2") == fsb2

    informer.observe_live_list([], informer.write_sequence, complete=True)
    assert informer.get_immutable_if_synced("fsb-2") is None

    # Concrete pending RV invalidated when a live GET observes deletionTimestamp or UID replacement.
    fsb3 = {
        "metadata": {"name": "fsb-3", "uid": "uid-3a", "generation": 1, "resourceVersion": "20"},
        "spec": {},
    }
    informer._handle_event({"type": "ADDED", "object": fsb3})
    informer.track_write(
        {"metadata": {"name": "fsb-3", "uid": "uid-3a", "resourceVersion": "21"}}
    )
    assert informer.get_immutable_if_synced("fsb-3") == fsb3

    informer.observe_live_get(
        "fsb-3",
        {
            "metadata": {
                "name": "fsb-3",
                "uid": "uid-3a",
                "resourceVersion": "22",
                "deletionTimestamp": "2026-01-01T00:00:00Z",
            }
        },
        informer.write_sequence,
    )
    assert informer.get_immutable_if_synced("fsb-3") is None
    informer._handle_event(
        {
            "type": "MODIFIED",
            "object": {"metadata": {"name": "fsb-3", "uid": "uid-3a", "resourceVersion": "21"}},
        }
    )
    assert informer.get_immutable_if_synced("fsb-3") is None
