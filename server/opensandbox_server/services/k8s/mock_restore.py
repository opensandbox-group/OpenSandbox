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

# Copyright 2026 Alibaba Group Holding Ltd.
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

"""
Injectable Mock restore state skeleton for VM snapshot restore (OSEP-0015 Phase 1).

This module models ONLY the control-plane state machine the server observes:
a restore request advances a restore target to Running on success and to
Failed (with a stable error code) on failure or timeout, failures are
retryable, and targets are cleanable.

It deliberately does NOT emulate — and must not be mistaken for — the real
restore path: containerd import, Kata/Firecracker RestoreTask, S3/GCS archive
download, execd health checks, and WarmMapping affinity all land in later
phases behind the real controller integration. The Mock exists so the server
create/validation flow and the Kubernetes controller restore branch can be
wired and tested before that data plane exists.
"""

from __future__ import annotations

from dataclasses import dataclass, field
from datetime import datetime, timedelta, timezone
from enum import Enum

RESTORE_FAILED_ERROR_CODE = "SNAPSHOT::RESTORE_FAILED"
RESTORE_TIMEOUT_ERROR_CODE = "SNAPSHOT::RESTORE_TIMEOUT"
DEFAULT_MOCK_RESTORE_TIMEOUT_SECONDS = 15 * 60


class MockRestoreOutcome(str, Enum):
    """Programmable outcome for the Mock executor."""

    SUCCEED = "succeed"
    FAIL = "fail"
    TIMEOUT = "timeout"


@dataclass
class MockRestoreStatus:
    """The observed restore state of a Mock restore target."""

    state: str
    error_code: str | None = None
    message: str | None = None


@dataclass
class MockBatchSandbox:
    """
    In-memory stand-in for a BatchSandbox created with ``restoreFromSnapshot``.

    Mirrors only the fields the restore state machine needs: the marker, the
    lifecycle phase, the attempt counter, and the cleanup flag.
    """

    name: str
    restore_from_snapshot: str
    created_at: datetime = field(default_factory=lambda: datetime.now(timezone.utc))
    phase: str = "Pending"
    attempts: int = 0
    cleaned: bool = False
    last_started_at: datetime | None = None

    def retry(self) -> None:
        """Reset a terminal failure so the next reconcile re-arms the restore."""
        if self.phase == "Running":
            raise ValueError("a Running restore cannot be retried")
        self.phase = "Pending"
        self.attempts = 0
        self.last_started_at = None
        # Re-arm the timeout deadline from the retry instant, mirroring a
        # server retry bridge that creates a fresh restore attempt.
        self.created_at = datetime.now(timezone.utc)

    def cleanup(self) -> bool:
        """Mark the target cleaned; idempotent (False on the second call)."""
        if self.cleaned:
            return False
        self.cleaned = True
        return True


class MockRestoreExecutor:
    """
    Injectable restore executor with a programmable outcome.

    ``reconcile`` advances a Mock target one step: the first reconcile claims
    the restore (attempts=1) and drives it to the configured terminal state;
    later reconciles are idempotent. The TIMEOUT outcome fails the target once
    ``timeout_seconds`` have elapsed since the restore was claimed.
    """

    def __init__(
        self,
        *,
        outcome: MockRestoreOutcome = MockRestoreOutcome.SUCCEED,
        timeout_seconds: int = DEFAULT_MOCK_RESTORE_TIMEOUT_SECONDS,
    ) -> None:
        self.outcome = outcome
        self.timeout_seconds = timeout_seconds
        self.attempts = 0

    def reconcile(self, sandbox: MockBatchSandbox) -> MockRestoreStatus:
        if sandbox.cleaned:
            return MockRestoreStatus(state="Failed", error_code=RESTORE_FAILED_ERROR_CODE, message="target cleaned")
        if sandbox.phase == "Running":
            return MockRestoreStatus(state="Running")
        # Failed is terminal: watch-driven reconciles observe the failure
        # without re-executing the restore. Only an explicit retry() (which
        # resets the phase to Pending) re-arms the executor.
        if sandbox.phase == "Failed":
            return MockRestoreStatus(state="Failed", error_code=RESTORE_FAILED_ERROR_CODE, message="restore failed (terminal; retry to re-arm)")

        if sandbox.attempts == 0:
            sandbox.attempts = 1
            sandbox.last_started_at = datetime.now(timezone.utc)
        self.attempts = sandbox.attempts

        # The timeout deadline is anchored to the target's creation (or the
        # retry instant, which resets created_at): a restore claimed late
        # still fails once the total budget since creation is spent, mirroring
        # the controller-side check on BatchSandbox.CreationTimestamp.
        elapsed_since_creation = datetime.now(timezone.utc) - sandbox.created_at

        if self.outcome is MockRestoreOutcome.SUCCEED:
            sandbox.phase = "Running"
            return MockRestoreStatus(state="Running")
        if self.outcome is MockRestoreOutcome.TIMEOUT:
            if elapsed_since_creation >= timedelta(seconds=self.timeout_seconds):
                sandbox.phase = "Failed"
                return MockRestoreStatus(
                    state="Failed",
                    error_code=RESTORE_TIMEOUT_ERROR_CODE,
                    message=f"restore exceeded {self.timeout_seconds}s",
                )
            # Deadline not yet reached; the attempt stays in flight.
            sandbox.phase = "Pending"
            return MockRestoreStatus(state="Pending")
        sandbox.phase = "Failed"
        return MockRestoreStatus(
            state="Failed",
            error_code=RESTORE_FAILED_ERROR_CODE,
            message="mock restore failed",
        )


__all__ = [
    "DEFAULT_MOCK_RESTORE_TIMEOUT_SECONDS",
    "RESTORE_FAILED_ERROR_CODE",
    "RESTORE_TIMEOUT_ERROR_CODE",
    "MockRestoreOutcome",
    "MockRestoreStatus",
    "MockBatchSandbox",
    "MockRestoreExecutor",
]
