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

"""Strict SnapshotRecord CR spec codec. No runtime/archive bytes are stored."""

from dataclasses import asdict
from datetime import datetime, timezone
import json

from pydantic import BaseModel, ConfigDict, Field, field_validator
from pydantic.alias_generators import to_camel

from opensandbox_server.services.snapshot_models import (
    SnapshotArtifact,
    SnapshotRecord,
    SnapshotRestoreConfig,
    SnapshotState,
    SnapshotStatusRecord,
    SnapshotType,
    SnapshotSubmission,
    SnapshotSubmissionPhase,
    SnapshotRestoreReference,
)

MAX_RECORD_BYTES = 256 * 1024


class _StrictModel(BaseModel):
    model_config = ConfigDict(
        extra="forbid", strict=True, alias_generator=to_camel, populate_by_name=True
    )


class _Artifact(_StrictModel):
    uri: str
    digest: str | None = None
    size_bytes: int | None = Field(default=None, ge=0)


class _Resources(_StrictModel):
    cpu: int = Field(gt=0)
    memory: int = Field(gt=0)


class _Restore(_StrictModel):
    image: str | None = None
    team_id: str | None = None
    artifact: _Artifact | None = None
    runtime_fingerprint: dict[str, str] | None = None
    resources: _Resources | None = None
    runtime_class_name: str | None = None
    runtime_uid: str | None = None
    runtime_generation: int | None = Field(default=None, ge=1)


def _utc(value: datetime | None):
    if value is not None:
        if value.tzinfo is None or value.utcoffset() is None:
            raise ValueError("Metadata timestamps require an explicit UTC offset")
        return value.astimezone(timezone.utc)
    return None


class _RestoreReference(_StrictModel):
    sandbox_id: str = Field(min_length=1)
    acquired_at: datetime

    _normalize = field_validator("acquired_at")(_utc)


class _Status(_StrictModel):
    state: SnapshotState
    reason: str | None = None
    message: str | None = None
    error_code: str | None = None
    last_transition_at: datetime | None = None

    _normalize = field_validator("last_transition_at")(_utc)


class _Submission(_StrictModel):
    token: str = Field(min_length=1)
    runtime_name: str = Field(min_length=1)
    deadline: datetime
    phase: SnapshotSubmissionPhase

    _normalize = field_validator("deadline")(_utc)


class _Record(_StrictModel):
    id: str = Field(min_length=1)
    source_sandbox_id: str = Field(min_length=1)
    name: str | None = None
    description: str | None = None
    snapshot_type: SnapshotType
    restore_config: _Restore
    status: _Status
    created_at: datetime
    updated_at: datetime
    submission: _Submission | None = None
    active_restore_references: list[_RestoreReference] = Field(default_factory=list)

    _normalize = field_validator("created_at", "updated_at")(_utc)


def metadata_spec_schema() -> dict:
    """The codec contract used to reject incompatible API discovery schemas."""
    return _Record.model_json_schema(by_alias=True)


def _json_datetime(value):
    if isinstance(value, datetime):
        # The existing dataclass defaults are naive UTC; normalize on write.
        return (
            value.replace(tzinfo=value.tzinfo or timezone.utc).astimezone(timezone.utc).isoformat()
        )
    raise TypeError(f"Not metadata JSON: {type(value).__name__}")


def encode_spec(record: SnapshotRecord) -> dict:
    data = asdict(record)
    data.pop("metadata_version")
    validated = _Record.model_validate_json(json.dumps(data, default=_json_datetime))
    spec = validated.model_dump(mode="json", by_alias=True, exclude_none=True)
    if not validated.active_restore_references:
        spec.pop("activeRestoreReferences")
    return spec


def decode_spec(spec: dict) -> SnapshotRecord:
    data = _Record.model_validate_json(json.dumps(spec))
    restore = data.restore_config
    return SnapshotRecord(
        id=data.id,
        source_sandbox_id=data.source_sandbox_id,
        name=data.name,
        description=data.description,
        snapshot_type=data.snapshot_type,
        restore_config=SnapshotRestoreConfig(
            **restore.model_dump(exclude={"artifact"}),
            artifact=SnapshotArtifact(**restore.artifact.model_dump())
            if restore.artifact
            else None,
        ),
        status=SnapshotStatusRecord(**data.status.model_dump()),
        created_at=data.created_at,
        updated_at=data.updated_at,
        submission=SnapshotSubmission(**data.submission.model_dump()) if data.submission else None,
        active_restore_references=tuple(
            SnapshotRestoreReference(**item.model_dump()) for item in data.active_restore_references
        ),
    )


def check_size(body: dict) -> None:
    if (
        len(json.dumps(body, ensure_ascii=False, separators=(",", ":")).encode("utf-8"))
        > MAX_RECORD_BYTES
    ):
        raise ValueError("Snapshot metadata exceeds the 256 KiB record limit")
