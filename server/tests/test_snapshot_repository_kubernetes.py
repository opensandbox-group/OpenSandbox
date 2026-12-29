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

"""Repository contract at the raw API boundary; real API acceptance is separate."""

from copy import deepcopy
from dataclasses import replace
from datetime import datetime, timedelta, timezone
import importlib
import importlib.util
import re
import json
from opensandbox_server.repositories.snapshots.serialization import MAX_RECORD_BYTES

from kubernetes.client import ApiException
import pytest

from opensandbox_server.services.snapshot_models import (
    SnapshotArtifact,
    SnapshotRecord,
    SnapshotRestoreReference,
    SnapshotRestoreConfig,
    SnapshotState,
    SnapshotStatusRecord,
    SnapshotType,
)
from opensandbox_server.services.snapshot_repository import SnapshotListQuery


class RawAPI:
    """Small API boundary fixture with observable persisted state and RV checks."""

    def __init__(self):
        self.objects = {}
        self.revision = 0
        self.failure = None
        self.list_script = []
        self.before_replace = None
        self.delete_options = None
        self.list_requests = []

    def _check(self):
        if self.failure:
            raise ApiException(status=self.failure)

    def _persist(self, body, uid=None):
        self.revision += 1
        obj = deepcopy(body)
        obj["metadata"].update(
            uid=uid or f"uid-{self.revision}", resourceVersion=str(self.revision)
        )
        self.objects[obj["metadata"]["name"]] = obj
        return deepcopy(obj)

    def create_namespaced_custom_object(self, **kwargs):
        self._check()
        body = kwargs["body"]
        if body["metadata"]["name"] in self.objects:
            raise ApiException(status=409)
        return self._persist(body)

    def get_namespaced_custom_object(self, **kwargs):
        self._check()
        if kwargs["name"] not in self.objects:
            raise ApiException(status=404)
        return deepcopy(self.objects[kwargs["name"]])

    def replace_namespaced_custom_object(self, **kwargs):
        self._check()
        if self.before_replace:
            callback, self.before_replace = self.before_replace, None
            callback()
        current = self.get_namespaced_custom_object(**kwargs)
        body = kwargs["body"]
        if body["metadata"]["resourceVersion"] != current["metadata"]["resourceVersion"]:
            raise ApiException(status=409)
        return self._persist(body, uid=current["metadata"]["uid"])

    def delete_namespaced_custom_object(self, **kwargs):
        self._check()
        self.delete_options = deepcopy(kwargs["body"])
        current = self.get_namespaced_custom_object(**kwargs)
        preconditions = kwargs["body"]["preconditions"]
        if (preconditions["uid"], preconditions["resourceVersion"]) != (
            current["metadata"]["uid"],
            current["metadata"]["resourceVersion"],
        ):
            raise ApiException(status=409)
        del self.objects[kwargs["name"]]
        return {"status": "Success"}

    def list_namespaced_custom_object(self, **kwargs):
        self._check()
        self.list_requests.append(kwargs)
        if self.list_script:
            value = self.list_script.pop(0)
            if isinstance(value, Exception):
                raise value
            return deepcopy(value)
        offset = int(kwargs.get("_continue") or 0)
        limit = kwargs["limit"]
        items = list(self.objects.values())
        next_offset = offset + limit
        return {
            "items": deepcopy(items[offset:next_offset]),
            "metadata": {
                "resourceVersion": str(self.revision),
                "continue": str(next_offset) if next_offset < len(items) else "",
            },
        }


@pytest.fixture
def module():
    name = "opensandbox_server.repositories.snapshots.kubernetes"
    if importlib.util.find_spec(name) is None:
        pytest.skip("Kubernetes metadata backend is missing; availability test fails explicitly")
    return importlib.import_module(name)


def test_metadata_backend_is_available():
    assert (
        importlib.util.find_spec("opensandbox_server.repositories.snapshots.kubernetes") is not None
    ), "Kubernetes metadata backend is missing"


@pytest.fixture
def stores(module):
    raw = RawAPI()
    first = module.KubernetesSnapshotRepository(module.KubernetesSnapshotAPI(raw, "metadata-test"))
    second = module.KubernetesSnapshotRepository(module.KubernetesSnapshotAPI(raw, "metadata-test"))
    return first, second, raw


def record(public_id="one", **kwargs):
    now = datetime(2026, 11, 16, tzinfo=timezone(timedelta(hours=8)))
    return SnapshotRecord(
        id=public_id,
        source_sandbox_id="source/unsafe:" + "x" * 100,
        created_at=now,
        updated_at=now,
        **kwargs,
    )


def test_two_instances_see_create_update_delete(stores):
    a, b, raw = stores
    original = record()
    saved = a.create(original)
    assert original.metadata_version is None
    assert b.get(saved.id) == saved
    changed = b.update(replace(saved, name="updated"))
    assert changed.metadata_version != saved.metadata_version
    assert a.get(saved.id).name == "updated"
    assert a.delete(saved.id, expected_version=changed.metadata_version)
    assert b.get(saved.id) is None
    assert b.delete(saved.id, expected_version=changed.metadata_version)
    assert raw.delete_options["preconditions"] == {
        "uid": changed.metadata_version.uid,
        "resourceVersion": changed.metadata_version.revision,
    }


@pytest.mark.parametrize("conditional", [False, True])
def test_stale_revision_is_rejected_even_when_state_matches(stores, conditional):
    a, b, _ = stores
    saved = a.create(record())
    newer = a.update(replace(saved, name="newer"))
    assert (
        b.update_if_state(replace(saved, name="late"), SnapshotState.CREATING)
        if conditional
        else b.update(replace(saved, name="late"))
    ) is None
    assert b.get(saved.id) == newer
    assert b.delete(saved.id, expected_version=saved.metadata_version) is False


def test_replace_conflict_between_fresh_get_and_replace_is_not_replayed(stores):
    a, b, raw = stores
    saved = a.create(record())
    raw.before_replace = lambda: b.update(replace(saved, name="winner"))
    assert a.update(replace(saved, name="late")) is None
    assert a.get(saved.id).name == "winner"


def test_recreated_id_cannot_be_adopted(stores):
    a, b, _ = stores
    old = a.create(record())
    assert a.delete(old.id, expected_version=old.metadata_version)
    new = b.create(record())
    assert new.metadata_version.uid != old.metadata_version.uid
    assert a.update(old) is None
    assert a.delete(old.id, expected_version=old.metadata_version) is False
    assert b.get(new.id) == new


def test_duplicate_create_is_explicit_conflict(stores, module):
    a, _, _ = stores
    a.create(record())
    with pytest.raises(module.SnapshotRepositoryConflict):
        a.create(record())


@pytest.mark.parametrize("operation", ["get", "list", "create", "update", "delete"])
@pytest.mark.parametrize("http_status", [403, 429, 500])
def test_backend_errors_are_never_missing_or_success(stores, module, operation, http_status):
    a, _, raw = stores
    saved = a.create(record())
    raw.failure = http_status
    calls = {
        "get": lambda: a.get(saved.id),
        "list": lambda: a.list(SnapshotListQuery()),
        "create": lambda: a.create(record("other")),
        "update": lambda: a.update(saved),
        "delete": lambda: a.delete(saved.id, expected_version=saved.metadata_version),
    }
    with pytest.raises(module.SnapshotRepositoryError):
        calls[operation]()


def test_collection_404_is_missing_crd_error(stores, module):
    a, _, raw = stores
    raw.failure = 404
    with pytest.raises(module.SnapshotRepositoryError):
        a.list(SnapshotListQuery())


def test_hash_names_safe_labels_utc_and_full_vm_roundtrip(stores):
    a, _, raw = stores
    public_id = "ID/invalid:" + "Long" * 100
    saved = a.create(
        record(
            public_id,
            snapshot_type=SnapshotType.VM_SNAPSHOT,
            restore_config=SnapshotRestoreConfig(
                artifact=SnapshotArtifact("s3://bucket/archive", "sha256:abc", 2**40),
                runtime_fingerprint={"kata": "4.1.0"},
                resources={"cpu": 2000, "memory": 4096},
                runtime_class_name="kata-fc",
                runtime_uid="runtime-uid",
                runtime_generation=7,
            ),
            status=SnapshotStatusRecord(state=SnapshotState.FAILED, error_code="FUTURE_CODE"),
        )
    )
    obj = next(iter(raw.objects.values()))
    name = obj["metadata"]["name"]
    assert len(name) <= 253
    assert all(
        len(part) <= 63 and re.fullmatch("[a-z0-9]([-a-z0-9]*[a-z0-9])?", part)
        for part in name.split(".")
    )
    for value in obj["metadata"]["labels"].values():
        assert len(value) <= 63 and re.fullmatch("[a-zA-Z0-9]([-a-zA-Z0-9_.]*[a-zA-Z0-9])?", value)
    assert obj["spec"]["createdAt"] == "2026-11-15T16:00:00Z"
    assert saved.restore_config.runtime_uid == "runtime-uid"
    assert saved.metadata_version.uid != "runtime-uid"
    assert a.get(public_id) == saved
    assert saved.restore_config.artifact.size_bytes == 2**40
    assert saved.status.error_code == "FUTURE_CODE"
    assert "metadataVersion" not in obj["spec"]


@pytest.mark.parametrize("corruption", ["unknown", "id", "version", "datetime", "map", "size"])
def test_corrupt_records_fail_closed(stores, module, corruption):
    a, _, raw = stores
    saved = a.create(record())
    obj = next(iter(raw.objects.values()))
    if corruption == "unknown":
        obj["spec"]["unexpected"] = "not allowed"
    elif corruption == "id":
        obj["spec"]["id"] = "wrong"
    elif corruption == "version":
        del obj["metadata"]["resourceVersion"]
    elif corruption == "datetime":
        obj["spec"]["createdAt"] = "2026-11-16T00:00:00"
    elif corruption == "map":
        obj["spec"]["restoreConfig"]["resources"] = {"cpu": 2}
    else:
        obj["spec"]["description"] = "x" * (256 * 1024)
    with pytest.raises(module.SnapshotRepositoryError):
        a.get(saved.id)


def test_unversioned_writes_and_oversized_create_fail_before_mutating(stores):
    a, _, raw = stores
    saved = a.create(record())
    with pytest.raises(ValueError, match="version"):
        a.update(record())
    with pytest.raises(ValueError, match="version"):
        a.delete(saved.id, expected_version=None)
    with pytest.raises(ValueError, match="256"):
        a.create(record("large", description="界" * (256 * 1024)))
    assert len(raw.objects) == 1


def test_record_size_limit_excludes_server_managed_metadata_overhead(stores, module):
    a, _, raw = stores
    # Choose a payload whose client request is valid but whose API response adds
    # only server-managed identity fields. The successful create must not become
    # an apparent failure after the API has already stored the object.
    def payload_size(length):
        return len(json.dumps(a._body(record("boundary", description="x" * length)),
                              ensure_ascii=False, separators=(",", ":")).encode("utf-8"))

    low, high = 0, MAX_RECORD_BYTES
    while low < high:
        middle = (low + high + 1) // 2
        if payload_size(middle) <= MAX_RECORD_BYTES:
            low = middle
        else:
            high = middle - 1
    description = "x" * low
    saved = a.create(record("boundary", description=description))
    assert saved.id == "boundary"
    assert len(raw.objects) == 1


def test_list_batches_global_sort_filter_and_page(stores):
    a, _, raw = stores
    for index in range(405):
        a.create(
            record(
                f"id-{index:03d}",
                status=SnapshotStatusRecord(
                    state=SnapshotState.READY if index % 2 else SnapshotState.FAILED
                ),
            )
        )
    result = a.list(
        SnapshotListQuery(
            page=2, page_size=3, source_sandbox_id=record().source_sandbox_id, states=["Ready"]
        )
    )
    assert result.total_items == 202
    assert [item.id for item in result.items] == ["id-397", "id-395", "id-393"]
    assert len(raw.list_requests) == 3
    assert all(request["limit"] == 200 for request in raw.list_requests)


def test_expired_continuation_discards_partial_results(stores):
    a, _, raw = stores
    a.create(record("old"))
    stale = deepcopy(next(iter(raw.objects.values())))
    saved = a.create(record("fresh"))
    fresh = deepcopy(raw.objects[next(reversed(raw.objects))])
    raw.list_script = [
        {"items": [stale], "metadata": {"continue": "old-token", "resourceVersion": "old"}},
        ApiException(status=410),
        {
            "items": [fresh],
            "metadata": {"continue": "", "resourceVersion": saved.metadata_version.revision},
        },
    ]
    result = a.list(SnapshotListQuery())
    assert [item.id for item in result.items] == ["fresh"]
    assert [request.get("_continue") for request in raw.list_requests] == ["", "old-token", ""]


def test_repeated_expiration_exhausts_two_restarts(stores, module):
    a, _, raw = stores
    raw.list_script = [ApiException(status=410) for _ in range(3)]
    with pytest.raises(module.SnapshotRepositoryError):
        a.list(SnapshotListQuery())
    assert len(raw.list_requests) == 3


def test_mid_list_failure_does_not_return_partial_success(stores, module):
    a, _, raw = stores
    a.create(record())
    item = deepcopy(next(iter(raw.objects.values())))
    raw.list_script = [
        {"items": [item], "metadata": {"continue": "next", "resourceVersion": "1"}},
        ApiException(status=500),
    ]
    with pytest.raises(module.SnapshotRepositoryError):
        a.list(SnapshotListQuery())


def test_scan_limit_rejects_10001_records(stores, module):
    a, _, raw = stores
    a.create(record())
    item = deepcopy(next(iter(raw.objects.values())))
    for index in range(10001):
        obj = deepcopy(item)
        public_id = f"bulk-{index}"
        obj["spec"]["id"] = public_id
        obj["metadata"]["name"] = module.snapshot_record_name(public_id)
        raw.objects[obj["metadata"]["name"]] = obj
    with pytest.raises(module.SnapshotRepositoryError, match="10,?000"):
        a.list(SnapshotListQuery())


@pytest.mark.parametrize("namespace", ["", " ", "bad/namespace"])
def test_namespace_must_be_explicit_and_valid(module, namespace):
    with pytest.raises(ValueError, match="namespace"):
        module.KubernetesSnapshotAPI(RawAPI(), namespace)


class LegacyReferenceAPI(RawAPI):
    """An old schema either rejects unknown fields or returns a pruned object."""

    def __init__(self, behavior="strict"):
        super().__init__()
        self.behavior = behavior

    def _persist(self, body, uid=None):
        body = deepcopy(body)
        if "activeRestoreReferences" in body["spec"]:
            if self.behavior == "strict":
                raise ApiException(status=400, reason="unknown field activeRestoreReferences")
            body["spec"].pop("activeRestoreReferences")
        return super()._persist(body, uid)


def test_empty_references_are_omitted_on_create_update_and_final_release(stores):
    a, _, raw = stores
    saved = a.create(record(status=SnapshotStatusRecord(state=SnapshotState.READY)))
    obj = raw.objects[a._body(saved)["metadata"]["name"]]
    assert "activeRestoreReferences" not in obj["spec"]
    updated = a.update(replace(saved, name="updated"))
    assert updated.active_restore_references == ()
    assert "activeRestoreReferences" not in next(iter(raw.objects.values()))["spec"]
    ref = SnapshotRestoreReference("consumer", datetime.now(timezone.utc))
    acquired = a.acquire_restore_reference(saved.id, ref)
    assert acquired.active_restore_references == (ref,)
    released = a.release_restore_reference(saved.id, ref.sandbox_id)
    assert released.active_restore_references == ()
    assert "activeRestoreReferences" not in next(iter(raw.objects.values()))["spec"]


def test_legacy_strict_schema_allows_ordinary_writes_but_rejects_reference_acquisition(module):
    raw = LegacyReferenceAPI()
    repo = module.KubernetesSnapshotRepository(module.KubernetesSnapshotAPI(raw, "metadata-test"))
    saved = repo.create(record(status=SnapshotStatusRecord(state=SnapshotState.READY)))
    changed = repo.update(replace(saved, name="ordinary"))
    assert changed.name == "ordinary"
    with pytest.raises(module.SnapshotRepositoryError):
        repo.acquire_restore_reference(saved.id, SnapshotRestoreReference("consumer", datetime.now(timezone.utc)))
    assert repo.get(saved.id) == changed


@pytest.mark.parametrize("operation", ["create", "update", "acquire"])
def test_pruned_reference_write_is_never_acknowledged(module, operation):
    raw = LegacyReferenceAPI("prune")
    repo = module.KubernetesSnapshotRepository(module.KubernetesSnapshotAPI(raw, "metadata-test"))
    ref = SnapshotRestoreReference("consumer", datetime.now(timezone.utc))
    saved = None
    if operation != "create":
        saved = repo.create(record(status=SnapshotStatusRecord(state=SnapshotState.READY)))
    with pytest.raises(module.SnapshotRepositoryError, match="reference"):
        if operation == "create":
            repo.create(record(active_restore_references=(ref,)))
        elif operation == "update":
            repo.update(replace(saved, active_restore_references=(ref,)))
        else:
            repo.acquire_restore_reference(saved.id, ref)


@pytest.mark.parametrize("field,value", [("sandboxId", "different-consumer"), ("acquiredAt", "2026-01-01T00:00:00Z")])
def test_reference_write_response_must_match_consumers_and_timestamps(stores, module, monkeypatch, field, value):
    repo, _, raw = stores
    saved = repo.create(record(status=SnapshotStatusRecord(state=SnapshotState.READY)))
    persist = raw._persist

    def altered(body, uid=None):
        body = deepcopy(body)
        body["spec"]["activeRestoreReferences"][0][field] = value
        return persist(body, uid)

    monkeypatch.setattr(raw, "_persist", altered)
    with pytest.raises(module.SnapshotRepositoryError, match="reference"):
        repo.acquire_restore_reference(saved.id, SnapshotRestoreReference("consumer", datetime.now(timezone.utc)))


def test_reference_release_response_cannot_retain_the_released_consumer(stores, module, monkeypatch):
    repo, _, raw = stores
    saved = repo.create(record(status=SnapshotStatusRecord(state=SnapshotState.READY)))
    ref = SnapshotRestoreReference("consumer", datetime.now(timezone.utc))
    acquired = repo.acquire_restore_reference(saved.id, ref)
    original = deepcopy(next(iter(raw.objects.values()))["spec"]["activeRestoreReferences"])
    persist = raw._persist

    def retain(body, uid=None):
        body = deepcopy(body)
        body["spec"]["activeRestoreReferences"] = original
        return persist(body, uid)

    monkeypatch.setattr(raw, "_persist", retain)
    with pytest.raises(module.SnapshotRepositoryError, match="reference"):
        repo.release_restore_reference(acquired.id, ref.sandbox_id)
