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
from typing import Any, TypeVar

from attrs import define as _attrs_define

T = TypeVar("T", bound="PoolCapacitySpec")


@_attrs_define
class PoolCapacitySpec:
    """Capacity configuration that controls the size of a resource pool.

    Attributes:
        buffer_max (int): Maximum number of nodes kept in the warm buffer.
        buffer_min (int): Minimum number of nodes that must remain in the buffer.
        pool_max (int): Maximum total number of nodes allowed in the entire pool.
        pool_min (int): Minimum total size of the pool.
    """

    buffer_max: int
    buffer_min: int
    pool_max: int
    pool_min: int

    def to_dict(self) -> dict[str, Any]:
        buffer_max = self.buffer_max

        buffer_min = self.buffer_min

        pool_max = self.pool_max

        pool_min = self.pool_min

        field_dict: dict[str, Any] = {}

        field_dict.update(
            {
                "bufferMax": buffer_max,
                "bufferMin": buffer_min,
                "poolMax": pool_max,
                "poolMin": pool_min,
            }
        )

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        buffer_max = d.pop("bufferMax")

        buffer_min = d.pop("bufferMin")

        pool_max = d.pop("poolMax")

        pool_min = d.pop("poolMin")

        pool_capacity_spec = cls(
            buffer_max=buffer_max,
            buffer_min=buffer_min,
            pool_max=pool_max,
            pool_min=pool_min,
        )

        return pool_capacity_spec
