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

from __future__ import annotations

from collections.abc import Mapping
from typing import TYPE_CHECKING, Any, TypeVar

from attrs import define as _attrs_define

if TYPE_CHECKING:
    from ..models.pool_capacity_spec import PoolCapacitySpec


T = TypeVar("T", bound="UpdatePoolRequest")


@_attrs_define
class UpdatePoolRequest:
    """Request to update an existing pool's capacity configuration. Only
    capacity settings can be updated after pool creation; updating the pod
    template requires recreating the pool. `capacitySpec.bufferMin` must not
    exceed `capacitySpec.bufferMax`.

        Attributes:
            capacity_spec (PoolCapacitySpec): Capacity configuration that controls the size of a resource pool.
    """

    capacity_spec: PoolCapacitySpec

    def to_dict(self) -> dict[str, Any]:
        capacity_spec = self.capacity_spec.to_dict()

        field_dict: dict[str, Any] = {}

        field_dict.update(
            {
                "capacitySpec": capacity_spec,
            }
        )

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        from ..models.pool_capacity_spec import PoolCapacitySpec

        d = dict(src_dict)
        capacity_spec = PoolCapacitySpec.from_dict(d.pop("capacitySpec"))

        update_pool_request = cls(
            capacity_spec=capacity_spec,
        )

        return update_pool_request
