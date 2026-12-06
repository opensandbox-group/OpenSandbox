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
"""
Pool resource management data models.

Models for pre-warmed Kubernetes resource pool management (`/v1/pools`).
Once created, sandboxes can reference a pool via ``extensions={"poolRef": "<name>"}``
during sandbox creation to reduce cold-start latency. Pool management requires
``runtime.type = "kubernetes"`` with a pool-capable workload provider.
"""

from datetime import datetime
from typing import Annotated, Any

from pydantic import (
    BaseModel,
    ConfigDict,
    Field,
    field_validator,
    model_validator,
)

NonNegativeInt = Annotated[int, Field(strict=True, ge=0)]


class PoolCapacitySpec(BaseModel):
    """Capacity configuration that controls the size of a resource pool."""

    buffer_max: NonNegativeInt = Field(
        alias="bufferMax",
        description="Maximum number of nodes kept in the warm buffer.",
    )
    buffer_min: NonNegativeInt = Field(
        alias="bufferMin",
        description="Minimum number of nodes that must remain in the buffer.",
    )
    pool_max: NonNegativeInt = Field(
        alias="poolMax",
        description="Maximum total number of nodes allowed in the entire pool.",
    )
    pool_min: NonNegativeInt = Field(
        alias="poolMin",
        description="Minimum total size of the pool.",
    )

    model_config = ConfigDict(populate_by_name=True)


def _check_buffer_bounds(capacity_spec: PoolCapacitySpec) -> None:
    if capacity_spec.buffer_min > capacity_spec.buffer_max:
        raise ValueError(
            "capacitySpec.bufferMin must not exceed capacitySpec.bufferMax."
        )


class CreatePoolRequest(BaseModel):
    """Request to create a new pre-warmed Kubernetes resource pool."""

    name: Annotated[
        str,
        Field(
            strict=True,
            pattern=r"^[a-z0-9]([-a-z0-9]*[a-z0-9])?$",
            max_length=253,
            description="Unique name for the pool (valid Kubernetes resource name).",
        ),
    ]
    template: dict[str, Any] = Field(
        description=(
            "Kubernetes PodTemplateSpec defining the pod configuration for "
            "pre-warmed nodes."
        ),
    )
    capacity_spec: PoolCapacitySpec = Field(
        alias="capacitySpec",
        description="Capacity configuration controlling pool size and warm buffer.",
    )

    model_config = ConfigDict(populate_by_name=True)

    @field_validator("template", mode="before")
    @classmethod
    def _validate_template_dict(cls, value: Any) -> dict[str, Any]:
        if type(value) is not dict:
            raise ValueError("template must be a JSON/YAML object.")
        return value

    @model_validator(mode="after")
    def _validate_capacity_bounds(self) -> "CreatePoolRequest":
        _check_buffer_bounds(self.capacity_spec)
        return self


class UpdatePoolRequest(BaseModel):
    """Request to update an existing pool's capacity configuration."""

    capacity_spec: PoolCapacitySpec = Field(
        alias="capacitySpec",
        description="New capacity configuration for the pool.",
    )

    model_config = ConfigDict(populate_by_name=True)

    @model_validator(mode="after")
    def _validate_capacity_bounds(self) -> "UpdatePoolRequest":
        _check_buffer_bounds(self.capacity_spec)
        return self


class PoolStatus(BaseModel):
    """Observed runtime state of a resource pool."""

    total: int = Field(
        description=(
            "Number of non-terminal, non-terminating pods plus outstanding "
            "allocations for terminal, terminating, or deleted pods."
        ),
    )
    allocated: int = Field(
        description="Number of nodes currently allocated to sandboxes."
    )
    available: int = Field(
        description="Number of nodes currently available in the pool."
    )
    revision: str = Field(description="Latest revision identifier of the pool.")

    model_config = ConfigDict(populate_by_name=True)


class PoolInfo(BaseModel):
    """Full representation of a pre-warmed Pool resource."""

    name: str = Field(description="Unique pool name.")
    capacity_spec: PoolCapacitySpec = Field(
        alias="capacitySpec",
        description="Capacity configuration of the pool.",
    )
    status: PoolStatus | None = Field(
        default=None,
        description="Observed runtime state of the pool; omitted if not yet reconciled.",
    )
    created_at: datetime | None = Field(
        default=None,
        alias="createdAt",
        description="Pool creation timestamp (RFC 3339 UTC).",
    )

    model_config = ConfigDict(populate_by_name=True)


class ListPoolsResponse(BaseModel):
    """Collection of resource pools."""

    items: list[PoolInfo] = Field(description="List of pools.")

    model_config = ConfigDict(populate_by_name=True)
