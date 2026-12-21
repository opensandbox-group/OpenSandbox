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
from attrs import field as _attrs_field

from ..types import UNSET, Unset

T = TypeVar("T", bound="Metrics")


@_attrs_define
class Metrics:
    """System resource usage metrics. Optional CPU throttling counters are relative to
    the first valid reading for the current sandbox allocation. Unavailable counters
    are omitted. Workload counters require a configured and active workload CPU quota.
    Optional pressure values are kernel avg10 percentages from the dedicated sandbox
    base cgroup (Linux cgroup v2 only, before runtime binding).

        Attributes:
            cpu_count (float): Number of CPU cores Example: 4.0.
            cpu_used_pct (float): CPU usage percentage Example: 45.5.
            mem_total_mib (float): Total memory in MiB Example: 8192.0.
            mem_used_mib (float): Used memory in MiB Example: 4096.0.
            timestamp (int): Timestamp when metrics were collected (Unix milliseconds) Example: 1700000000000.
            cpu_nr_throttled (int | Unset): Number of periods throttled by the sandbox base CPU quota.
            cpu_throttled_usec (int | Unset): Time throttled by the sandbox base CPU quota, in microseconds.
            workload_cpu_nr_throttled (int | Unset): Number of periods throttled by the workload CPU quota (cgroup v2 only).
            workload_cpu_throttled_usec (int | Unset): Time throttled by the workload CPU quota, in microseconds (cgroup v2
                only).
            cpu_some_pressure_avg10 (float | Unset): Sandbox CPU some pressure avg10 percentage.
            mem_full_pressure_avg10 (float | Unset): Sandbox memory full pressure avg10 percentage.
            io_full_pressure_avg10 (float | Unset): Sandbox I/O full pressure avg10 percentage.
    """

    cpu_count: float
    cpu_used_pct: float
    mem_total_mib: float
    mem_used_mib: float
    timestamp: int
    cpu_nr_throttled: int | Unset = UNSET
    cpu_throttled_usec: int | Unset = UNSET
    workload_cpu_nr_throttled: int | Unset = UNSET
    workload_cpu_throttled_usec: int | Unset = UNSET
    cpu_some_pressure_avg10: float | Unset = UNSET
    mem_full_pressure_avg10: float | Unset = UNSET
    io_full_pressure_avg10: float | Unset = UNSET
    additional_properties: dict[str, Any] = _attrs_field(init=False, factory=dict)

    def to_dict(self) -> dict[str, Any]:
        cpu_count = self.cpu_count

        cpu_used_pct = self.cpu_used_pct

        mem_total_mib = self.mem_total_mib

        mem_used_mib = self.mem_used_mib

        timestamp = self.timestamp

        cpu_nr_throttled = self.cpu_nr_throttled

        cpu_throttled_usec = self.cpu_throttled_usec

        workload_cpu_nr_throttled = self.workload_cpu_nr_throttled

        workload_cpu_throttled_usec = self.workload_cpu_throttled_usec

        cpu_some_pressure_avg10 = self.cpu_some_pressure_avg10

        mem_full_pressure_avg10 = self.mem_full_pressure_avg10

        io_full_pressure_avg10 = self.io_full_pressure_avg10

        field_dict: dict[str, Any] = {}
        field_dict.update(self.additional_properties)
        field_dict.update(
            {
                "cpu_count": cpu_count,
                "cpu_used_pct": cpu_used_pct,
                "mem_total_mib": mem_total_mib,
                "mem_used_mib": mem_used_mib,
                "timestamp": timestamp,
            }
        )
        if cpu_nr_throttled is not UNSET:
            field_dict["cpu_nr_throttled"] = cpu_nr_throttled
        if cpu_throttled_usec is not UNSET:
            field_dict["cpu_throttled_usec"] = cpu_throttled_usec
        if workload_cpu_nr_throttled is not UNSET:
            field_dict["workload_cpu_nr_throttled"] = workload_cpu_nr_throttled
        if workload_cpu_throttled_usec is not UNSET:
            field_dict["workload_cpu_throttled_usec"] = workload_cpu_throttled_usec
        if cpu_some_pressure_avg10 is not UNSET:
            field_dict["cpu_some_pressure_avg10"] = cpu_some_pressure_avg10
        if mem_full_pressure_avg10 is not UNSET:
            field_dict["mem_full_pressure_avg10"] = mem_full_pressure_avg10
        if io_full_pressure_avg10 is not UNSET:
            field_dict["io_full_pressure_avg10"] = io_full_pressure_avg10

        return field_dict

    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        cpu_count = d.pop("cpu_count")

        cpu_used_pct = d.pop("cpu_used_pct")

        mem_total_mib = d.pop("mem_total_mib")

        mem_used_mib = d.pop("mem_used_mib")

        timestamp = d.pop("timestamp")

        cpu_nr_throttled = d.pop("cpu_nr_throttled", UNSET)

        cpu_throttled_usec = d.pop("cpu_throttled_usec", UNSET)

        workload_cpu_nr_throttled = d.pop("workload_cpu_nr_throttled", UNSET)

        workload_cpu_throttled_usec = d.pop("workload_cpu_throttled_usec", UNSET)

        cpu_some_pressure_avg10 = d.pop("cpu_some_pressure_avg10", UNSET)

        mem_full_pressure_avg10 = d.pop("mem_full_pressure_avg10", UNSET)

        io_full_pressure_avg10 = d.pop("io_full_pressure_avg10", UNSET)

        metrics = cls(
            cpu_count=cpu_count,
            cpu_used_pct=cpu_used_pct,
            mem_total_mib=mem_total_mib,
            mem_used_mib=mem_used_mib,
            timestamp=timestamp,
            cpu_nr_throttled=cpu_nr_throttled,
            cpu_throttled_usec=cpu_throttled_usec,
            workload_cpu_nr_throttled=workload_cpu_nr_throttled,
            workload_cpu_throttled_usec=workload_cpu_throttled_usec,
            cpu_some_pressure_avg10=cpu_some_pressure_avg10,
            mem_full_pressure_avg10=mem_full_pressure_avg10,
            io_full_pressure_avg10=io_full_pressure_avg10,
        )

        metrics.additional_properties = d
        return metrics

    @property
    def additional_keys(self) -> list[str]:
        return list(self.additional_properties.keys())

    def __getitem__(self, key: str) -> Any:
        return self.additional_properties[key]

    def __setitem__(self, key: str, value: Any) -> None:
        self.additional_properties[key] = value

    def __delitem__(self, key: str) -> None:
        del self.additional_properties[key]

    def __contains__(self, key: str) -> bool:
        return key in self.additional_properties
