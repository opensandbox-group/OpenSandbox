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

"""Optional shared snapshot metadata. Not enabled until submission wiring passes."""

from base64 import b32encode
from dataclasses import replace
from hashlib import sha256

from kubernetes.client import ApiException

from opensandbox_server.repositories.snapshots.kubernetes_api import (
    GROUP,
    VERSION,
    KubernetesSnapshotAPI,
)
from opensandbox_server.repositories.snapshots.serialization import (
    check_size,
    decode_spec,
    encode_spec,
)
from opensandbox_server.services.snapshot_models import (
    SnapshotRecord,
    SnapshotRestoreReference,
    SnapshotState,
    SnapshotVersion,
)
from opensandbox_server.services.snapshot_repository import SnapshotListQuery, SnapshotListResult

REPOSITORY_LABEL = "sandbox.opensandbox.io/metadata-store"
SOURCE_LABEL = "sandbox.opensandbox.io/source-id"
STATE_LABEL = "sandbox.opensandbox.io/snapshot-state"


class SnapshotRepositoryError(RuntimeError):
    """The metadata backend cannot provide a trustworthy result."""


class SnapshotRepositoryConflict(SnapshotRepositoryError):
    """A public ID already exists; it must not be adopted or replaced."""


def snapshot_record_name(public_id: str) -> str:
    digest = sha256(public_id.encode("utf-8")).hexdigest()
    return f"snapshot-{digest[:32]}.{digest[32:]}"


def _source_label(public_id: str) -> str:
    return (
        "s"
        + b32encode(sha256(public_id.encode("utf-8")).digest()).decode("ascii").rstrip("=").lower()
    )


def _version(value: SnapshotVersion | None) -> SnapshotVersion:
    if value is None or not value.uid or not value.revision:
        raise ValueError("A persisted metadata version is required")
    return value


class KubernetesSnapshotRepository:
    def __init__(self, api: KubernetesSnapshotAPI):
        self._api = api

    def close(self) -> None:
        self._api.close()

    def _body(self, record: SnapshotRecord) -> dict:
        body = {
            "apiVersion": f"{GROUP}/{VERSION}",
            "kind": "SnapshotRecord",
            "metadata": {
                "name": snapshot_record_name(record.id),
                "namespace": self._api.namespace,
                "labels": {
                    REPOSITORY_LABEL: "snapshotrecords",
                    SOURCE_LABEL: _source_label(record.source_sandbox_id),
                    STATE_LABEL: record.status.state.value,
                },
            },
            "spec": encode_spec(record),
        }
        check_size(body["spec"])
        return body

    def _record(self, obj: dict, requested_id: str | None = None) -> SnapshotRecord:
        try:
            check_size(obj["spec"])
            if obj["apiVersion"] != f"{GROUP}/{VERSION}" or obj["kind"] != "SnapshotRecord":
                raise ValueError("Unexpected metadata resource kind")
            record = decode_spec(obj["spec"])
            meta = obj["metadata"]
            if (requested_id is not None and record.id != requested_id) or meta[
                "name"
            ] != snapshot_record_name(record.id):
                raise ValueError("Metadata ID/name mismatch")
            if meta.get("namespace") != self._api.namespace or meta.get("deletionTimestamp"):
                raise ValueError("Metadata record is deleting or in another namespace")
            labels = meta.get("labels", {})
            if (
                labels.get(REPOSITORY_LABEL) != "snapshotrecords"
                or labels.get(SOURCE_LABEL) != _source_label(record.source_sandbox_id)
                or labels.get(STATE_LABEL) != record.status.state.value
            ):
                raise ValueError("Metadata labels do not match its spec")
            version = SnapshotVersion(meta["uid"], meta["resourceVersion"])
            if not isinstance(version.uid, str) or not isinstance(version.revision, str):
                raise ValueError("Metadata version must be a string")
            return replace(record, metadata_version=_version(version))
        except Exception as exc:
            raise SnapshotRepositoryError("Invalid SnapshotRecord metadata or schema") from exc

    def create(self, record: SnapshotRecord) -> SnapshotRecord:
        body = self._body(record)
        try:
            obj = self._api.create(body)
        except ApiException as exc:
            if exc.status == 409:
                raise SnapshotRepositoryConflict(f"Snapshot {record.id} already exists") from exc
            raise SnapshotRepositoryError(
                f"Kubernetes metadata create failed (HTTP {exc.status})"
            ) from exc
        except Exception as exc:
            raise SnapshotRepositoryError("Kubernetes metadata create is unavailable") from exc
        return self._written_record(obj, record)

    def _written_record(self, obj: dict, requested: SnapshotRecord) -> SnapshotRecord:
        persisted = self._record(obj, requested.id)
        if persisted.active_restore_references != requested.active_restore_references:
            raise SnapshotRepositoryError("Snapshot restore reference write was not preserved")
        return persisted

    def get(self, snapshot_id: str) -> SnapshotRecord | None:
        try:
            obj = self._api.get(snapshot_record_name(snapshot_id))
        except ApiException as exc:
            if exc.status == 404:
                return None
            raise SnapshotRepositoryError(
                f"Kubernetes metadata get failed (HTTP {exc.status})"
            ) from exc
        except Exception as exc:
            raise SnapshotRepositoryError("Kubernetes metadata get is unavailable") from exc
        return self._record(obj, snapshot_id)

    def update(self, record: SnapshotRecord) -> SnapshotRecord | None:
        return self._update(record)

    def update_if_state(
        self, record: SnapshotRecord, expected_state: SnapshotState
    ) -> SnapshotRecord | None:
        return self._update(record, expected_state)

    def _update(
        self, record: SnapshotRecord, expected_state: SnapshotState | None = None
    ) -> SnapshotRecord | None:
        expected = _version(record.metadata_version)
        current = self.get(record.id)
        if (
            current is None
            or current.metadata_version != expected
            or (expected_state is not None and current.status.state != expected_state)
        ):
            return None
        body = self._body(record)
        body["metadata"].update(uid=expected.uid, resourceVersion=expected.revision)
        check_size(body["spec"])
        try:
            obj = self._api.replace(snapshot_record_name(record.id), body)
        except ApiException as exc:
            if exc.status in (404, 409):
                return None
            raise SnapshotRepositoryError(
                f"Kubernetes metadata replace failed (HTTP {exc.status})"
            ) from exc
        except Exception as exc:
            raise SnapshotRepositoryError("Kubernetes metadata replace is unavailable") from exc
        return self._written_record(obj, record)

    def delete(self, snapshot_id: str, *, expected_version: SnapshotVersion | None) -> bool:
        expected = _version(expected_version)
        current = self.get(snapshot_id)
        if current is None:
            return True
        if current.metadata_version != expected or current.active_restore_references:
            return False
        try:
            self._api.delete(snapshot_record_name(snapshot_id), expected.uid, expected.revision)
        except ApiException as exc:
            if exc.status == 404:
                return True
            if exc.status == 409:
                return False
            raise SnapshotRepositoryError(
                f"Kubernetes metadata delete failed (HTTP {exc.status})"
            ) from exc
        except Exception as exc:
            raise SnapshotRepositoryError("Kubernetes metadata delete is unavailable") from exc
        return True

    def acquire_restore_reference(
        self, snapshot_id: str, reference: SnapshotRestoreReference
    ) -> SnapshotRecord | None:
        current = self.get(snapshot_id)
        if current is None or current.status.state is not SnapshotState.READY:
            return None
        if any(item.sandbox_id == reference.sandbox_id for item in current.active_restore_references):
            return current
        updated = replace(
            current,
            active_restore_references=(*current.active_restore_references, reference),
        )
        return self._update(updated, SnapshotState.READY)

    def release_restore_reference(
        self, snapshot_id: str, sandbox_id: str
    ) -> SnapshotRecord | None:
        current = self.get(snapshot_id)
        if current is None:
            return None
        references = tuple(
            item for item in current.active_restore_references if item.sandbox_id != sandbox_id
        )
        if len(references) == len(current.active_restore_references):
            return current
        return self._update(replace(current, active_restore_references=references))

    def list(self, query: SnapshotListQuery) -> SnapshotListResult:
        selector = f"{REPOSITORY_LABEL}=snapshotrecords"
        # Filter and globally sort the bounded complete scan, just like SQLite.
        for attempt in range(3):
            items: list[SnapshotRecord] = []
            continuation = ""
            seen_tokens: set[str] = set()
            seen_ids: set[str] = set()
            collection_version = None
            try:
                while True:
                    page = self._api.list(continuation=continuation, selector=selector)
                    if not isinstance(page.get("items"), list) or not isinstance(
                        page.get("metadata"), dict
                    ):
                        raise SnapshotRepositoryError("Invalid metadata collection response")
                    metadata = page["metadata"]
                    rv = metadata.get("resourceVersion")
                    if (
                        not isinstance(rv, str)
                        or not rv
                        or (collection_version is not None and collection_version != rv)
                    ):
                        raise SnapshotRepositoryError(
                            "Metadata list snapshot changed between pages"
                        )
                    collection_version = rv
                    if len(items) + len(page["items"]) > 10000:
                        raise SnapshotRepositoryError(
                            "Metadata scan exceeds the 10,000 record limit"
                        )
                    for obj in page["items"]:
                        record = self._record(obj)
                        if record.id in seen_ids:
                            raise SnapshotRepositoryError("Duplicate metadata ID in collection")
                        seen_ids.add(record.id)
                        items.append(record)
                    continuation = metadata.get("continue", "")
                    if not isinstance(continuation, str):
                        raise SnapshotRepositoryError("Invalid metadata continuation")
                    if not continuation:
                        filtered = [
                            item
                            for item in items
                            if (
                                not query.source_sandbox_id
                                or item.source_sandbox_id == query.source_sandbox_id
                            )
                            and (not query.states or item.status.state.value in query.states)
                        ]
                        filtered.sort(key=lambda item: (item.created_at, item.id), reverse=True)
                        size = max(query.page_size, 1)
                        offset = (max(query.page, 1) - 1) * size
                        return SnapshotListResult(filtered[offset : offset + size], len(filtered))
                    if continuation in seen_tokens:
                        raise SnapshotRepositoryError("Repeated metadata continuation")
                    seen_tokens.add(continuation)
            except ApiException as exc:
                if exc.status == 410 and attempt < 2:
                    continue
                raise SnapshotRepositoryError(
                    f"Kubernetes metadata list failed (HTTP {exc.status})"
                ) from exc
            except SnapshotRepositoryError:
                raise
            except Exception as exc:
                raise SnapshotRepositoryError("Kubernetes metadata list is unavailable") from exc
        raise SnapshotRepositoryError("Metadata continuation retry limit exhausted")
