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
Pool model converter utilities.

Provides conversion functions between generated lifecycle API models and
public domain models for pre-warmed Kubernetes resource pool management.
"""

from opensandbox.api.lifecycle.models.create_pool_request import (
    CreatePoolRequest as ApiCreatePoolRequest,
)
from opensandbox.api.lifecycle.models.create_pool_request_template import (
    CreatePoolRequestTemplate,
)
from opensandbox.api.lifecycle.models.list_pools_response import (
    ListPoolsResponse as ApiListPoolsResponse,
)
from opensandbox.api.lifecycle.models.pool_capacity_spec import (
    PoolCapacitySpec as ApiPoolCapacitySpec,
)
from opensandbox.api.lifecycle.models.pool_response import (
    PoolResponse as ApiPoolResponse,
)
from opensandbox.api.lifecycle.models.update_pool_request import (
    UpdatePoolRequest as ApiUpdatePoolRequest,
)
from opensandbox.api.lifecycle.types import Unset
from opensandbox.exceptions import InvalidArgumentException
from opensandbox.models.pools import (
    CreatePoolRequest,
    ListPoolsResponse,
    PoolCapacitySpec,
    PoolInfo,
    PoolStatus,
    UpdatePoolRequest,
)


def validate_pool_name(pool_name: str) -> str:
    """Validate that ``pool_name`` is a non-empty single path segment."""
    if not pool_name or not pool_name.strip():
        raise InvalidArgumentException("Pool name cannot be empty.")
    if (
        pool_name in (".", "..")
        or "/" in pool_name
        or "\\" in pool_name
        or "\x00" in pool_name
        or any(ch.isspace() or ord(ch) < 32 or ord(ch) == 127 for ch in pool_name)
    ):
        raise InvalidArgumentException(
            f"Invalid pool name '{pool_name}': pool name must be a single path segment without slashes or whitespace."
        )
    return pool_name


class PoolModelConverter:
    """Converts between generated lifecycle pool models and public domain models."""

    @staticmethod
    def to_api_capacity_spec(spec: PoolCapacitySpec) -> ApiPoolCapacitySpec:
        return ApiPoolCapacitySpec(
            buffer_max=spec.buffer_max,
            buffer_min=spec.buffer_min,
            pool_max=spec.pool_max,
            pool_min=spec.pool_min,
        )

    @staticmethod
    def to_api_create_pool_request(
        request: CreatePoolRequest,
    ) -> ApiCreatePoolRequest:
        return ApiCreatePoolRequest(
            name=request.name,
            template=CreatePoolRequestTemplate.from_dict(request.template),
            capacity_spec=PoolModelConverter.to_api_capacity_spec(
                request.capacity_spec
            ),
        )

    @staticmethod
    def to_api_update_pool_request(
        request: UpdatePoolRequest,
    ) -> ApiUpdatePoolRequest:
        return ApiUpdatePoolRequest(
            capacity_spec=PoolModelConverter.to_api_capacity_spec(
                request.capacity_spec
            ),
        )

    @staticmethod
    def to_pool_info(api_pool: ApiPoolResponse) -> PoolInfo:
        status = None
        if not isinstance(api_pool.status, Unset):
            status = PoolStatus(
                total=api_pool.status.total,
                allocated=api_pool.status.allocated,
                available=api_pool.status.available,
                revision=api_pool.status.revision,
            )

        created_at = (
            None if isinstance(api_pool.created_at, Unset) else api_pool.created_at
        )

        return PoolInfo(
            name=api_pool.name,
            capacitySpec=PoolCapacitySpec(
                bufferMax=api_pool.capacity_spec.buffer_max,
                bufferMin=api_pool.capacity_spec.buffer_min,
                poolMax=api_pool.capacity_spec.pool_max,
                poolMin=api_pool.capacity_spec.pool_min,
            ),
            status=status,
            createdAt=created_at,
        )

    @staticmethod
    def to_list_pools_response(
        api_response: ApiListPoolsResponse,
    ) -> ListPoolsResponse:
        items = api_response.items if hasattr(api_response, "items") else []
        return ListPoolsResponse(
            items=[PoolModelConverter.to_pool_info(p) for p in items]
        )
