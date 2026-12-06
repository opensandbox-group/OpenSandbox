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
    from ..models.create_pool_request_template import CreatePoolRequestTemplate
    from ..models.pool_capacity_spec import PoolCapacitySpec


T = TypeVar("T", bound="CreatePoolRequest")


@_attrs_define
class CreatePoolRequest:
    """Request to create a new pre-warmed resource pool. `capacitySpec.bufferMin`
    must not exceed `capacitySpec.bufferMax`.

        Attributes:
            name (str): Unique name for the pool (valid Kubernetes resource name).
            template (CreatePoolRequestTemplate): Kubernetes PodTemplateSpec defining the pod configuration for
                pre-warmed nodes. Follows the same schema as `spec.template` in a
                Kubernetes Deployment.
            capacity_spec (PoolCapacitySpec): Capacity configuration that controls the size of a resource pool.
    """

    name: str
    template: CreatePoolRequestTemplate
    capacity_spec: PoolCapacitySpec

    def to_dict(self) -> dict[str, Any]:
        name = self.name

        template = self.template.to_dict()

        capacity_spec = self.capacity_spec.to_dict()

        field_dict: dict[str, Any] = {}

        field_dict.update(
            {
                "name": name,
                "template": template,
                "capacitySpec": capacity_spec,
            }
        )

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        from ..models.create_pool_request_template import CreatePoolRequestTemplate
        from ..models.pool_capacity_spec import PoolCapacitySpec

        d = dict(src_dict)
        name = d.pop("name")

        template = CreatePoolRequestTemplate.from_dict(d.pop("template"))

        capacity_spec = PoolCapacitySpec.from_dict(d.pop("capacitySpec"))

        create_pool_request = cls(
            name=name,
            template=template,
            capacity_spec=capacity_spec,
        )

        return create_pool_request
