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

T = TypeVar("T", bound="PoolStatus")


@_attrs_define
class PoolStatus:
    """Observed runtime state of a pool.

    Attributes:
        total (int): Number of non-terminal, non-terminating pods plus outstanding
            allocations for terminal, terminating, or deleted pods.
        allocated (int): Number of nodes currently allocated to sandboxes.
        available (int): Number of nodes currently available in the pool.
        revision (str): Latest revision identifier of the pool.
    """

    total: int
    allocated: int
    available: int
    revision: str

    def to_dict(self) -> dict[str, Any]:
        total = self.total

        allocated = self.allocated

        available = self.available

        revision = self.revision

        field_dict: dict[str, Any] = {}

        field_dict.update(
            {
                "total": total,
                "allocated": allocated,
                "available": available,
                "revision": revision,
            }
        )

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        total = d.pop("total")

        allocated = d.pop("allocated")

        available = d.pop("available")

        revision = d.pop("revision")

        pool_status = cls(
            total=total,
            allocated=allocated,
            available=available,
            revision=revision,
        )

        return pool_status
