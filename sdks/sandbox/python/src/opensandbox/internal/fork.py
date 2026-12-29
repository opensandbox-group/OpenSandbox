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
"""Shared lifecycle rules for snapshot-backed forks."""

from collections.abc import Iterator
from contextlib import contextmanager
from datetime import timedelta

from opensandbox.exceptions import (
    InvalidArgumentException,
    SandboxApiException,
    SandboxException,
    SandboxReadyTimeoutException,
    SandboxTimeoutException,
)
from opensandbox.internal.readiness import ReadinessBudget
from opensandbox.models.sandboxes import SnapshotInfo


def validate_fork(
    count: int,
    max_concurrency: int,
    ready_timeout: timedelta,
    extensions: dict[str, str] | None,
) -> None:
    for name, value in (("count", count), ("max_concurrency", max_concurrency)):
        if isinstance(value, bool) or not isinstance(value, int) or value <= 0:
            raise InvalidArgumentException(f"{name} must be a positive integer")
    if ready_timeout <= timedelta(0):
        raise InvalidArgumentException("ready_timeout must be positive")
    if extensions and extensions.get("poolRef", "").strip():
        raise InvalidArgumentException("fork cannot be used with extensions.poolRef")


@contextmanager
def snapshot_budget(snapshot_id: str, timeout: timedelta) -> Iterator[ReadinessBudget]:
    try:
        yield ReadinessBudget(timeout, timedelta(milliseconds=200))
    except SandboxReadyTimeoutException as error:
        raise SandboxReadyTimeoutException(
            f"Timed out waiting for snapshot {snapshot_id}", cause=error
        ) from error


def snapshot_ready(snapshot: SnapshotInfo) -> bool:
    status = snapshot.status
    if status.state == "Creating":
        return False
    if status.state != "Ready":
        raise SandboxException(
            f"Cannot fork from snapshot {snapshot.id} ({status.state}): "
            f"{status.message or status.reason or 'snapshot is not ready'}"
        )
    return True


def is_snapshot_delete_conflict(error: SandboxApiException) -> bool:
    # A restorable snapshot may still be publishing, and a terminated branch
    # can retain its snapshot reference until finalization completes.
    return error.status_code == 409 and error.error.code in {
        "SNAPSHOT::INVALID_STATE",
        "SNAPSHOT::DELETE_CONFLICT",
    }


@contextmanager
def ignore_not_found() -> Iterator[None]:
    """A branch may have expired or been destroyed separately before batch cleanup."""
    try:
        yield
    except SandboxApiException as error:
        if error.status_code != 404:
            raise


@contextmanager
def snapshot_delete_budget(
    snapshot_id: str, timeout: timedelta
) -> Iterator[ReadinessBudget]:
    """Share one request timeout across all attempts to delete the snapshot."""
    budget = ReadinessBudget(timeout, timedelta(milliseconds=200))
    try:
        with ignore_not_found():
            yield budget
    except SandboxReadyTimeoutException as error:
        raise SandboxTimeoutException(
            f"Timed out deleting snapshot {snapshot_id}"
        ) from (budget.last_error or error)
