#
# Copyright 2025 The OpenSandbox Authors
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
Metrics model converter utilities.

Provides conversion functions between API models and domain models for metrics operations.
"""

from opensandbox.api.execd.models import Metrics
from opensandbox.api.execd.types import Unset
from opensandbox.models.sandboxes import SandboxMetrics


class MetricsModelConverter:
    """
    Metrics model converter utilities.

    Provides static methods to convert between API models and domain models
    for metrics operations.
    """

    @staticmethod
    def to_sandbox_metrics(api_metrics: Metrics) -> SandboxMetrics:
        """Convert API Metrics to domain SandboxMetrics."""
        return SandboxMetrics(
            cpu_count=api_metrics.cpu_count,
            cpu_used_percentage=api_metrics.cpu_used_pct,
            memory_total_in_mib=api_metrics.mem_total_mib,
            memory_used_in_mib=api_metrics.mem_used_mib,
            timestamp=api_metrics.timestamp,
            cpu_nr_throttled=(
                None if isinstance(api_metrics.cpu_nr_throttled, Unset) else api_metrics.cpu_nr_throttled
            ),
            cpu_throttled_usec=(
                None if isinstance(api_metrics.cpu_throttled_usec, Unset) else api_metrics.cpu_throttled_usec
            ),
            workload_cpu_nr_throttled=(
                None if isinstance(api_metrics.workload_cpu_nr_throttled, Unset) else api_metrics.workload_cpu_nr_throttled
            ),
            workload_cpu_throttled_usec=(
                None if isinstance(api_metrics.workload_cpu_throttled_usec, Unset) else api_metrics.workload_cpu_throttled_usec
            ),
            cpu_some_pressure_avg10=(
                None if isinstance(api_metrics.cpu_some_pressure_avg10, Unset) else api_metrics.cpu_some_pressure_avg10
            ),
            mem_full_pressure_avg10=(
                None if isinstance(api_metrics.mem_full_pressure_avg10, Unset) else api_metrics.mem_full_pressure_avg10
            ),
            io_full_pressure_avg10=(
                None if isinstance(api_metrics.io_full_pressure_avg10, Unset) else api_metrics.io_full_pressure_avg10
            ),
        )
