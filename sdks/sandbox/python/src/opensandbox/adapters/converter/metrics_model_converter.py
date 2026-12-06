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

import json
import logging
import math
from typing import Any

from pydantic import ValidationError

from opensandbox.api.execd.models import Metrics
from opensandbox.models.sandboxes import SandboxMetrics

logger = logging.getLogger(__name__)


def _is_finite_number(value: Any) -> bool:
    return (
        isinstance(value, (int, float))
        and not isinstance(value, bool)
        and math.isfinite(value)
    )


def _is_valid_timestamp(value: Any) -> bool:
    return isinstance(value, int) and not isinstance(value, bool)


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
        )

    @classmethod
    def parse_stream_payload(cls, payload: str) -> SandboxMetrics | None:
        """Decode one JSON payload from ``/metrics/watch`` into ``SandboxMetrics``.

        Returns ``None`` when the frame carries a transient server error
        (``{"error": "..."}``) or cannot be validated as a metrics snapshot.
        Unknown extra fields are ignored for forward compatibility.
        """
        try:
            decoded: Any = json.loads(payload)
        except json.JSONDecodeError:
            logger.warning("Skipping malformed JSON in metrics stream")
            return None

        if not isinstance(decoded, dict):
            logger.warning("Skipping non-object JSON payload in metrics stream")
            return None

        if decoded.get("error"):
            logger.warning(
                "Metrics stream reported transient error: %s", decoded["error"]
            )
            return None

        if not (
            _is_finite_number(decoded.get("cpu_count"))
            and _is_finite_number(decoded.get("cpu_used_pct"))
            and _is_finite_number(decoded.get("mem_total_mib"))
            and _is_finite_number(decoded.get("mem_used_mib"))
            and _is_valid_timestamp(decoded.get("timestamp"))
        ):
            logger.warning("Skipping incomplete or non-numeric metrics payload")
            return None

        try:
            return cls.to_sandbox_metrics(Metrics.from_dict(decoded))
        except (KeyError, TypeError, ValueError, ValidationError) as exc:
            logger.warning("Skipping invalid metrics payload: %s", exc)
            return None


class MetricsStreamParser:
    """Incremental line parser for ``/metrics/watch`` SSE and NDJSON streams."""

    def __init__(self) -> None:
        self._first_line = True
        self._data_lines: list[str] = []

    def feed_line(self, raw_line: str) -> SandboxMetrics | None:
        line = raw_line
        if self._first_line:
            line = line.lstrip("\ufeff")
            self._first_line = False

        stripped = line.strip()
        if not stripped:
            return self.flush()

        if stripped.startswith((":", "event:", "id:", "retry:")):
            return None

        if stripped.startswith("data:"):
            data_part = stripped[5:]
            if data_part.startswith(" "):
                data_part = data_part[1:]
            trimmed = data_part.strip()
            if not trimmed:
                return None

            if self._data_lines:
                combined = "\n".join([*self._data_lines, data_part])
                try:
                    json.loads(combined)
                except json.JSONDecodeError:
                    try:
                        json.loads(trimmed)
                    except json.JSONDecodeError:
                        self._data_lines.append(data_part)
                        return None
                    self._data_lines.clear()
                    return MetricsModelConverter.parse_stream_payload(trimmed)
                self._data_lines.clear()
                return MetricsModelConverter.parse_stream_payload(combined)

            try:
                json.loads(trimmed)
            except json.JSONDecodeError:
                if trimmed.startswith("{"):
                    self._data_lines.append(data_part)
                else:
                    logger.warning("Skipping malformed JSON in metrics stream")
                return None
            return MetricsModelConverter.parse_stream_payload(trimmed)

        self._data_lines.clear()
        return MetricsModelConverter.parse_stream_payload(stripped)

    def flush(self) -> SandboxMetrics | None:
        if not self._data_lines:
            return None
        payload = "\n".join(self._data_lines).strip()
        self._data_lines.clear()
        if not payload:
            return None
        return MetricsModelConverter.parse_stream_payload(payload)
