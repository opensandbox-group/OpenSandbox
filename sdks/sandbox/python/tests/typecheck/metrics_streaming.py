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

"""Type-check public metrics protocols for backward compatibility and streaming narrowing."""

from contextlib import aclosing, closing
from typing import Protocol

from opensandbox.adapters.metrics_adapter import MetricsAdapter
from opensandbox.models.sandboxes import SandboxMetrics
from opensandbox.sandbox import Sandbox
from opensandbox.services import Metrics, StreamingMetrics
from opensandbox.sync.adapters.metrics_adapter import MetricsAdapterSync
from opensandbox.sync.sandbox import SandboxSync
from opensandbox.sync.services import MetricsSync, StreamingMetricsSync


class _LegacyAsyncMetrics(Protocol):
    async def get_metrics(self, sandbox_id: str) -> SandboxMetrics: ...


class _LegacySyncMetrics(Protocol):
    def get_metrics(self, sandbox_id: str) -> SandboxMetrics: ...


class _CustomLegacyAsyncMetrics:
    async def get_metrics(self, sandbox_id: str) -> SandboxMetrics:
        raise NotImplementedError


class _CustomLegacySyncMetrics:
    def get_metrics(self, sandbox_id: str) -> SandboxMetrics:
        raise NotImplementedError


def accept_legacy_metrics_adapters(
    async_proto: _LegacyAsyncMetrics,
    sync_proto: _LegacySyncMetrics,
    async_impl: _CustomLegacyAsyncMetrics,
    sync_impl: _CustomLegacySyncMetrics,
) -> tuple[Metrics, MetricsSync, Metrics, MetricsSync]:
    return async_proto, sync_proto, async_impl, sync_impl


def accept_builtin_streaming_adapters(
    async_adapter: MetricsAdapter,
    sync_adapter: MetricsAdapterSync,
) -> tuple[Metrics, StreamingMetrics, MetricsSync, StreamingMetricsSync]:
    return async_adapter, async_adapter, sync_adapter, sync_adapter


async def consume_async_streaming(sandbox: Sandbox, metrics: Metrics) -> None:
    async with aclosing(sandbox.watch_metrics()) as stream:
        async for _sample in stream:
            break

    if isinstance(metrics, StreamingMetrics):
        async with aclosing(metrics.watch_metrics(sandbox.id)) as stream:
            async for _sample in stream:
                break


def consume_sync_streaming(sandbox: SandboxSync, metrics: MetricsSync) -> None:
    with closing(sandbox.watch_metrics()) as stream:
        for _sample in stream:
            break

    if isinstance(metrics, StreamingMetricsSync):
        with closing(metrics.watch_metrics(sandbox.id)) as stream:
            for _sample in stream:
                break
