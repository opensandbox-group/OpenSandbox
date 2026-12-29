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

"""Durable submission reconciliation. It observes; it never submits work."""

from dataclasses import replace
from datetime import datetime, timezone

from opensandbox_server.services.snapshot_models import (
    SnapshotRecord,
    SnapshotState,
    SnapshotStatusRecord,
    SnapshotSubmissionPhase,
)
from opensandbox_server.services.snapshot_repository import SnapshotRepository
from opensandbox_server.services.snapshot_runtime import SnapshotRuntimeStatus


def reconcile_submission(
    record: SnapshotRecord,
    repository: SnapshotRepository,
    runtime,
    build_status,
    *,
    observed: SnapshotRuntimeStatus | None = None,
) -> SnapshotRecord:
    submission = record.submission
    version = record.metadata_version
    if submission is None or version is None:
        raise ValueError("Durable submission needs a persisted metadata identity")
    if record.status.state not in (SnapshotState.CREATING, SnapshotState.READY):
        return record
    now = datetime.now(timezone.utc)
    if observed is None:
        try:
            observed = runtime.inspect_snapshot_submission(
                record.id,
                submission=submission,
                metadata_uid=version.uid,
                source_sandbox_id=record.source_sandbox_id,
                snapshot_type=record.snapshot_type,
            )
        except Exception:
            observed = SnapshotRuntimeStatus(
                state=SnapshotState.CREATING, reason="snapshot_runtime_inspect_failed"
            )

    if not isinstance(observed, SnapshotRuntimeStatus):
        observed = SnapshotRuntimeStatus(
            state=SnapshotState.CREATING,
            reason="snapshot_runtime_inspect_failed",
        )
    if observed.snapshot_type is not None and observed.snapshot_type is not record.snapshot_type:
        record = replace(record, snapshot_type=observed.snapshot_type)
    if (
        submission.phase is SnapshotSubmissionPhase.BOUND
        and observed.reason == "snapshot_submission_pending"
    ):
        observed = SnapshotRuntimeStatus(
            state=SnapshotState.FAILED,
            reason="snapshot_runtime_missing_bound_cr",
            error_code="RUNTIME_INCOMPATIBLE",
            message="The runtime snapshot bound to this metadata record no longer exists.",
        )

    definite_failure = observed.state is SnapshotState.FAILED and (
        observed.error_code in ("CAPABILITY_NOT_SUPPORTED", "RUNTIME_INCOMPATIBLE")
        or observed.reason in ("snapshot_source_inspect_failed", "snapshot_runtime_conflict")
    )
    if definite_failure:
        updated = replace(
            record,
            status=SnapshotStatusRecord(
                state=SnapshotState.FAILED,
                reason=observed.reason,
                message=observed.message,
                error_code=observed.error_code or "RUNTIME_INCOMPATIBLE",
                last_transition_at=now,
            ),
            updated_at=now,
        )
    elif observed.reason in ("snapshot_runtime_inspect_failed", "snapshot_submission_pending") or (
        not observed.runtime_uid
    ):
        # An API timeout can mean the create succeeded. Never replay it.
        if submission.phase is SnapshotSubmissionPhase.BOUND or now < submission.deadline:
            return record
        updated = replace(
            record,
            status=SnapshotStatusRecord(
                state=SnapshotState.FAILED,
                reason="snapshot_submission_uncertain",
                error_code="SUBMISSION_UNCERTAIN",
                message="Submission deadline expired with unknown outcome; checkpoint will not be resubmitted.",
                last_transition_at=now,
            ),
            updated_at=now,
        )
    elif (
        observed.submission_metadata_uid != version.uid
        or observed.submission_token != submission.token
        or type(observed.runtime_generation) is not int
        or observed.runtime_generation < 1
        or (
            record.restore_config.runtime_uid is not None
            and (
                observed.runtime_uid != record.restore_config.runtime_uid
                or observed.runtime_generation != record.restore_config.runtime_generation
            )
        )
    ):
        updated = replace(
            record,
            status=SnapshotStatusRecord(
                state=SnapshotState.FAILED,
                reason="snapshot_runtime_conflict",
                error_code="RUNTIME_INCOMPATIBLE",
                message="Runtime identity does not match the persisted snapshot submission.",
                last_transition_at=now,
            ),
            updated_at=now,
        )
    else:
        config = replace(
            record.restore_config,
            runtime_uid=observed.runtime_uid,
            runtime_generation=observed.runtime_generation,
        )
        bound = replace(
            record,
            restore_config=config,
            submission=replace(submission, phase=SnapshotSubmissionPhase.BOUND),
        )
        if observed.state is SnapshotState.CREATING:
            if submission.phase is SnapshotSubmissionPhase.BOUND:
                return record
            updated = replace(bound, updated_at=now)
        elif observed.state is SnapshotState.DELETING:
            updated = replace(
                bound,
                status=SnapshotStatusRecord(
                    state=SnapshotState.DELETING,
                    reason="snapshot_runtime_deleting",
                    message=observed.message,
                    last_transition_at=now,
                ),
                updated_at=now,
            )
        else:
            updated = build_status(bound, observed, allow_initial_identity=True)
            if updated is None:
                return record
            if updated.status.state is record.status.state:
                updated.status.last_transition_at = record.status.last_transition_at
    persisted = repository.update_if_state(updated, record.status.state)
    # Return a new observation for readers, never replay this write after conflict.
    return persisted or repository.get(record.id) or record
