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

import datetime
from collections.abc import Mapping
from typing import TYPE_CHECKING, Any, TypeVar

from attrs import define as _attrs_define
from dateutil.parser import isoparse

from ..types import UNSET, Unset

if TYPE_CHECKING:
    from ..models.pool_capacity_spec import PoolCapacitySpec
    from ..models.pool_status import PoolStatus


T = TypeVar("T", bound="PoolResponse")


@_attrs_define
class PoolResponse:
    """Full representation of a Pool resource.

    Attributes:
        name (str): Unique pool name.
        capacity_spec (PoolCapacitySpec): Capacity configuration that controls the size of a resource pool.
        status (PoolStatus | Unset): Observed runtime state of a pool.
        created_at (datetime.datetime | Unset): Pool creation timestamp (RFC 3339 UTC).
    """

    name: str
    capacity_spec: PoolCapacitySpec
    status: PoolStatus | Unset = UNSET
    created_at: datetime.datetime | Unset = UNSET

    def to_dict(self) -> dict[str, Any]:
        name = self.name

        capacity_spec = self.capacity_spec.to_dict()

        status: dict[str, Any] | Unset = UNSET
        if not isinstance(self.status, Unset):
            status = self.status.to_dict()

        created_at: str | Unset = UNSET
        if not isinstance(self.created_at, Unset):
            created_at = self.created_at.isoformat()

        field_dict: dict[str, Any] = {}

        field_dict.update(
            {
                "name": name,
                "capacitySpec": capacity_spec,
            }
        )
        if status is not UNSET:
            field_dict["status"] = status
        if created_at is not UNSET:
            field_dict["createdAt"] = created_at

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        from ..models.pool_capacity_spec import PoolCapacitySpec
        from ..models.pool_status import PoolStatus

        d = dict(src_dict)
        name = d.pop("name")

        capacity_spec = PoolCapacitySpec.from_dict(d.pop("capacitySpec"))

        _status = d.pop("status", UNSET)
        status: PoolStatus | Unset
        if isinstance(_status, Unset):
            status = UNSET
        else:
            status = PoolStatus.from_dict(_status)

        _created_at = d.pop("createdAt", UNSET)
        created_at: datetime.datetime | Unset
        if isinstance(_created_at, Unset):
            created_at = UNSET
        else:
            created_at = isoparse(_created_at)

        pool_response = cls(
            name=name,
            capacity_spec=capacity_spec,
            status=status,
            created_at=created_at,
        )

        return pool_response
