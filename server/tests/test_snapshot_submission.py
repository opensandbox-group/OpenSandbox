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

"""Interleaved real services with synthetic API boundaries, never VM proof."""

from copy import deepcopy
from dataclasses import replace
from datetime import datetime, timedelta, timezone

import pytest
from kubernetes.client import ApiException

from opensandbox_server.api.schema import (
    CreateSnapshotRequest,
    ListSnapshotsRequest,
    SnapshotFilter,
)
from opensandbox_server.repositories.snapshots.kubernetes import (
    KubernetesSnapshotAPI,
    KubernetesSnapshotRepository,
)
from opensandbox_server.repositories.snapshots.sqlite import SQLiteSnapshotRepository
from opensandbox_server.services.k8s.snapshot_runtime import KubernetesSnapshotRuntime
from opensandbox_server.services.snapshot_models import SnapshotState
from opensandbox_server.services.snapshot_runtime import SnapshotRuntimeStatus
from opensandbox_server.services.snapshot_service import PersistedSnapshotService
from tests.test_k8s_snapshot_runtime import FakeK8sClient, SANDBOX_ID
from tests.test_snapshot_repository_kubernetes import RawAPI
from tests.test_snapshot_service import StubSandboxService

UID_ANNOTATION = "sandbox.opensandbox.io/snapshot-record-uid"
TOKEN_ANNOTATION = "sandbox.opensandbox.io/snapshot-submission-token"


class SimulatedCrash(BaseException):
    pass


class RuntimeAPI(FakeK8sClient):
    def __init__(self, snapshot_type="VMSnapshot"):
        super().__init__(
            runtime_class="kata-firecracker" if snapshot_type == "VMSnapshot" else None
        )
        self.before_create = None
        self.after_create = None
        self.read_error = None

    def create_custom_object(self, **kwargs):
        if self.before_create:
            self.before_create()
        stored = super().create_custom_object(**kwargs)
        stored["metadata"].update(uid="runtime-uid", generation=1, resourceVersion="1")
        stored["status"] = {"phase": "Committing"}
        if self.after_create:
            self.after_create()
        return deepcopy(stored)

    def get_custom_object(self, **kwargs):
        if kwargs["plural"] == "sandboxsnapshots" and self.read_error:
            raise ApiException(status=self.read_error)
        return super().get_custom_object(**kwargs)


@pytest.fixture(params=["sqlite", "kubernetes"])
def repos(request, tmp_path):
    if request.param == "sqlite":
        first = SQLiteSnapshotRepository(tmp_path / "submission.db")
        return first, SQLiteSnapshotRepository(first.db_path)
    raw = RawAPI()
    return (
        KubernetesSnapshotRepository(KubernetesSnapshotAPI(raw, "default")),
        KubernetesSnapshotRepository(KubernetesSnapshotAPI(raw, "default")),
    )


def service(repo, api, *, recover=True):
    runtime = KubernetesSnapshotRuntime(
        api,
        namespace="default",
        enable_vm_snapshot=True,
        vm_runtime_class_name="kata-firecracker",
        wait_timeout_seconds=0,
        poll_interval_seconds=0,
    )
    return PersistedSnapshotService(
        repo, StubSandboxService(), runtime, recover_unfinished_snapshots=recover
    )


def pending_record(repo):
    from opensandbox_server.services.snapshot_repository import SnapshotListQuery

    return repo.list(SnapshotListQuery()).items[0]


def test_other_replica_startup_get_list_background_preserve_submission_window(repos):
    a, b = repos
    api = RuntimeAPI()
    first = service(a, api)
    others = []

    def pause_before_cr():
        second = service(b, api)
        others.append(second)
        saved = pending_record(b)
        assert saved.status.state is SnapshotState.CREATING
        assert saved.submission.phase.value == "Submitting"
        assert saved.submission.token
        assert saved.submission.deadline > datetime.now(timezone.utc)
        assert second.get_snapshot(saved.id).status.state == "Creating"
        assert (
            second.list_snapshots(ListSnapshotsRequest(filter=SnapshotFilter()))
            .items[0]
            .status.state
            == "Creating"
        )
        second.reconcile_vm_snapshots_once()
        assert b.get(saved.id).status.state is SnapshotState.CREATING

    api.before_create = pause_before_cr
    try:
        response = first.create_snapshot(
            SANDBOX_ID, CreateSnapshotRequest(snapshotType="VMSnapshot")
        )
        stored = b.get(response.id)
        assert response.status.state == "Creating"
        assert stored.submission.phase.value == "Bound"
        assert stored.restore_config.runtime_uid == "runtime-uid"
        cr = next(iter(api.objects.values()))
        assert cr["metadata"]["annotations"][UID_ANNOTATION] == stored.metadata_version.uid
        assert cr["metadata"]["annotations"][TOKEN_ANNOTATION] == stored.submission.token
        assert len(api.created) == 1
    finally:
        first.close()
        for other in others:
            other.close()


@pytest.mark.parametrize("snapshot_type", ["Rootfs", "VMSnapshot"])
def test_crash_after_cr_creation_is_bound_by_another_replica_without_resubmission(
    repos, snapshot_type
):
    a, b = repos
    api = RuntimeAPI(snapshot_type)
    first = service(a, api)
    api.after_create = lambda: (_ for _ in ()).throw(SimulatedCrash())
    try:
        with pytest.raises(SimulatedCrash):
            first.create_snapshot(SANDBOX_ID, CreateSnapshotRequest(snapshotType=snapshot_type))
    finally:
        first.close()
    saved = pending_record(a)
    assert saved.submission.phase.value == "Submitting"
    api.after_create = None
    second = service(b, api)
    try:
        bound = a.get(saved.id)
        assert bound.submission.phase.value == "Bound"
        assert bound.restore_config.runtime_uid == "runtime-uid"
        assert bound.status.state is SnapshotState.CREATING
        assert len(api.created) == 1
        if snapshot_type == "Rootfs":
            cr = next(iter(api.objects.values()))
            cr["status"] = {
                "phase": "Succeed",
                "containers": [{"containerName": "sandbox", "imageUri": "snapshot:image"}],
            }
            assert second.get_snapshot(saved.id).status.state == "Ready"
            assert a.get(saved.id).restore_config.image == "snapshot:image"
    finally:
        second.close()


def test_deadline_expiry_is_uncertain_failure_and_late_creator_cannot_revive_it(repos):
    a, b = repos
    api = RuntimeAPI()
    first = service(a, api)
    api.before_create = lambda: (_ for _ in ()).throw(SimulatedCrash())
    try:
        with pytest.raises(SimulatedCrash):
            first.create_snapshot(SANDBOX_ID, CreateSnapshotRequest(snapshotType="VMSnapshot"))
    finally:
        first.close()
    saved = pending_record(a)
    expired = a.update(
        replace(
            saved,
            submission=replace(
                saved.submission, deadline=datetime.now(timezone.utc) - timedelta(seconds=1)
            ),
        )
    )
    api.before_create = None
    second = service(b, api)
    try:
        failed = a.get(saved.id)
        assert failed.status.state is SnapshotState.FAILED
        assert failed.status.reason == "snapshot_submission_uncertain"
        assert failed.status.error_code == "SUBMISSION_UNCERTAIN"
        first._complete_snapshot(
            expired,
            SnapshotRuntimeStatus(
                state=SnapshotState.CREATING, runtime_uid="late-uid", runtime_generation=1
            ),
            allow_initial_identity=True,
        )
        second.reconcile_vm_snapshots_once()
        assert a.get(saved.id) == failed
        assert len(api.created) == 0
    finally:
        second.close()


@pytest.mark.parametrize("annotation", [UID_ANNOTATION, TOKEN_ANNOTATION])
def test_recovery_rejects_foreign_submission_identity(repos, annotation):
    a, b = repos
    api = RuntimeAPI()
    first = service(a, api)
    api.after_create = lambda: (_ for _ in ()).throw(SimulatedCrash())
    try:
        with pytest.raises(SimulatedCrash):
            first.create_snapshot(SANDBOX_ID, CreateSnapshotRequest(snapshotType="VMSnapshot"))
    finally:
        first.close()
    saved = pending_record(a)
    cr = next(iter(api.objects.values()))
    cr["metadata"].setdefault("annotations", {})[annotation] = "foreign"
    second = service(b, api)
    try:
        failed = a.get(saved.id)
        assert failed.status.state is SnapshotState.FAILED
        assert failed.status.error_code == "RUNTIME_INCOMPATIBLE"
        assert failed.restore_config.runtime_uid is None
        assert len(api.created) == 1
    finally:
        second.close()


def test_read_failure_during_submission_is_not_absence_and_never_resubmits(repos):
    a, b = repos
    api = RuntimeAPI()
    first = service(a, api)
    api.before_create = lambda: (_ for _ in ()).throw(SimulatedCrash())
    try:
        with pytest.raises(SimulatedCrash):
            first.create_snapshot(SANDBOX_ID, CreateSnapshotRequest(snapshotType="VMSnapshot"))
    finally:
        first.close()
    api.read_error = 503
    second = service(b, api)
    try:
        stored = pending_record(a)
        assert stored.status.state is SnapshotState.CREATING
        assert second.get_snapshot(stored.id).status.state == "Creating"
        second.reconcile_vm_snapshots_once()
        assert a.get(stored.id).status.state is SnapshotState.CREATING
        assert len(api.created) == 0
    finally:
        second.close()


def test_bound_snapshot_missing_cr_is_not_still_ready_or_creating(repos):
    a, b = repos
    api = RuntimeAPI()
    first = service(a, api)
    second = service(b, api, recover=False)
    try:
        response = first.create_snapshot(
            SANDBOX_ID, CreateSnapshotRequest(snapshotType="VMSnapshot")
        )
        assert a.get(response.id).submission.phase.value == "Bound"
        api.objects.clear()
        observed = second.get_snapshot(response.id)
        assert observed.status.state == "Failed"
        assert observed.status.error_code == "RUNTIME_INCOMPATIBLE"
        assert len(api.created) == 1
    finally:
        first.close()
        second.close()


def test_invalid_submission_inspection_result_preserves_pending_state(repos):
    a, b = repos
    api = RuntimeAPI()
    first = service(a, api)
    api.before_create = lambda: (_ for _ in ()).throw(SimulatedCrash())
    try:
        with pytest.raises(SimulatedCrash):
            first.create_snapshot(SANDBOX_ID, CreateSnapshotRequest(snapshotType="VMSnapshot"))
    finally:
        first.close()
    saved = pending_record(a)
    second = service(b, api, recover=False)
    second._snapshot_runtime.inspect_snapshot_submission = lambda *_args, **_kwargs: None
    try:
        assert second.get_snapshot(saved.id).status.state == "Creating"
        assert a.get(saved.id).metadata_version == saved.metadata_version
    finally:
        second.close()
