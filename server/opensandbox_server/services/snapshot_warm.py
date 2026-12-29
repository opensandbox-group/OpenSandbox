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

"""Public prewarm orchestration; metadata lookup precedes runtime admission."""

from typing import NoReturn
from uuid import UUID

from fastapi import HTTPException
from kubernetes.client import ApiException
from urllib3.exceptions import HTTPError

from opensandbox_server.services.snapshot_models import SnapshotState, SnapshotType
from opensandbox_server.services.snapshot_runtime import SnapshotRuntimeUnavailable


def warm_error(status_code: int, code: str, message: str) -> NoReturn:
    raise HTTPException(status_code=status_code, detail={"code": code, "message": message})


def public_warm(service, snapshot_id, request=None):
    try:
        UUID(snapshot_id)
    except (ValueError, TypeError):
        warm_error(404, "SNAPSHOT::NOT_FOUND", "Public snapshot UUID not found.")
    record = service._snapshot_repository.get(snapshot_id)
    if record is None:
        warm_error(404, "SNAPSHOT::NOT_FOUND", "Public snapshot UUID not found.")
    if (
        record.snapshot_type is not SnapshotType.VM_SNAPSHOT
        or record.status.state is not SnapshotState.READY
    ):
        warm_error(409, "SNAPSHOT::NOT_READY", "Prewarming requires a Ready VMSnapshot.")
    config = record.restore_config
    if (
        not config.runtime_uid
        or type(config.runtime_generation) is not int
        or config.runtime_generation < 1
    ):
        warm_error(409, "SNAPSHOT::IDENTITY_CONFLICT", "Snapshot has no bound runtime identity.")
    operation = getattr(
        service._snapshot_runtime,
        "warm_snapshot" if request is not None else "get_snapshot_warm",
        None,
    )
    if not callable(operation):
        warm_error(
            501,
            "CAPABILITY_NOT_SUPPORTED",
            "Prewarming requires the Kubernetes VM snapshot runtime.",
        )
    try:
        return operation(record, request) if request is not None else operation(record)
    except (ApiException, HTTPError, SnapshotRuntimeUnavailable, OSError) as exc:
        raise HTTPException(
            status_code=503,
            detail={
                "code": "SNAPSHOT::RUNTIME_UNAVAILABLE",
                "message": "Prewarming backend is unavailable; retry after checking server permissions and node connectivity.",
            },
        ) from exc
