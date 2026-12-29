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
#

from __future__ import annotations

from collections.abc import Mapping
from typing import TYPE_CHECKING, Any, TypeVar, cast

from attrs import define as _attrs_define

from ..types import UNSET, Unset

if TYPE_CHECKING:
    from ..models.warm_snapshot_request_node_selector import WarmSnapshotRequestNodeSelector


T = TypeVar("T", bound="WarmSnapshotRequest")


@_attrs_define
class WarmSnapshotRequest:
    """Select explicit nodes or equality labels; omitting both returns 400.

    Attributes:
        target_nodes (list[str] | Unset):
        node_selector (WarmSnapshotRequestNodeSelector | Unset): Kubernetes equality labels; label keys and values must
            be valid.
    """

    target_nodes: list[str] | Unset = UNSET
    node_selector: WarmSnapshotRequestNodeSelector | Unset = UNSET

    def to_dict(self) -> dict[str, Any]:
        target_nodes: list[str] | Unset = UNSET
        if not isinstance(self.target_nodes, Unset):
            target_nodes = self.target_nodes

        node_selector: dict[str, Any] | Unset = UNSET
        if not isinstance(self.node_selector, Unset):
            node_selector = self.node_selector.to_dict()

        field_dict: dict[str, Any] = {}

        field_dict.update({})
        if target_nodes is not UNSET:
            field_dict["targetNodes"] = target_nodes
        if node_selector is not UNSET:
            field_dict["nodeSelector"] = node_selector

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        from ..models.warm_snapshot_request_node_selector import WarmSnapshotRequestNodeSelector

        d = dict(src_dict)
        target_nodes = cast(list[str], d.pop("targetNodes", UNSET))

        _node_selector = d.pop("nodeSelector", UNSET)
        node_selector: WarmSnapshotRequestNodeSelector | Unset
        if isinstance(_node_selector, Unset):
            node_selector = UNSET
        else:
            node_selector = WarmSnapshotRequestNodeSelector.from_dict(_node_selector)

        warm_snapshot_request = cls(
            target_nodes=target_nodes,
            node_selector=node_selector,
        )

        return warm_snapshot_request
