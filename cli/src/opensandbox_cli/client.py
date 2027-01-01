# Copyright 2026 The OpenSandbox Authors.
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

"""SDK client factory stored in Click context."""

from __future__ import annotations

from dataclasses import dataclass, field
from datetime import timedelta
from pathlib import Path
from time import monotonic
from typing import Any

import httpx
from opensandbox.config.connection_sync import ConnectionConfigSync
from opensandbox.sync.manager import SandboxManagerSync
from opensandbox.sync.sandbox import SandboxSync
from opensandbox.transport._deadline_sync import DEADLINE_EXTENSION

from opensandbox_cli.output import OutputFormatter


class _WaitTransport(httpx.BaseTransport):
    def __init__(self, inner: httpx.BaseTransport, deadline: float) -> None:
        self.inner = inner
        self.deadline = deadline

    def handle_request(self, request: httpx.Request) -> httpx.Response:
        # The SDK enforces this absolute deadline across retries and socket reads.
        request.extensions[DEADLINE_EXTENSION] = min(
            self.deadline,
            request.extensions.get(DEADLINE_EXTENSION, self.deadline),
        )
        return self.inner.handle_request(request)


@dataclass
class ClientContext:
    """Shared context passed via ``ctx.obj`` to all Click commands."""

    resolved_config: dict[str, Any]
    config_path: Path
    cli_overrides: dict[str, Any]
    output: OutputFormatter = field(init=False)
    _connection_config: ConnectionConfigSync | None = field(
        default=None, init=False, repr=False
    )
    _owned_transport: httpx.BaseTransport | None = field(
        default=None, init=False, repr=False
    )
    _manager: SandboxManagerSync | None = field(
        default=None, init=False, repr=False
    )

    def __post_init__(self) -> None:
        self.output = OutputFormatter(
            "table",
            color=self.resolved_config.get("color", True),
        )

    @property
    def connection_config(self) -> ConnectionConfigSync:
        if self._connection_config is None:
            cfg = self.resolved_config
            # Passing `transport` marks ConnectionConfigSync.owns_transport False so
            # individual Sandbox/Manager close() calls do not tear down the shared
            # pool mid-command; ClientContext.close() closes it at CLI exit.
            transport = ConnectionConfigSync().new_owned_transport()
            self._owned_transport = transport
            self._connection_config = ConnectionConfigSync(
                api_key=cfg.get("api_key"),
                domain=cfg.get("domain"),
                protocol=cfg.get("protocol", "http"),
                request_timeout=timedelta(seconds=cfg.get("request_timeout", 30)),
                use_server_proxy=cfg.get("use_server_proxy", False),
                transport=transport,
            )
        return self._connection_config

    def get_manager(self) -> SandboxManagerSync:
        """Return a lazily-created ``SandboxManagerSync``."""
        if self._manager is None:
            self._manager = SandboxManagerSync.create(self.connection_config)
        return self._manager

    def connect_sandbox(
        self,
        sandbox_id: str,
        *,
        skip_health_check: bool = True,
        deadline: float | None = None,
    ) -> SandboxSync:
        config = self.connection_config
        if deadline is not None:
            assert config.transport is not None
            transport = _WaitTransport(config.transport, deadline)
            return SandboxSync.connect(
                sandbox_id,
                connection_config=config.model_copy(update={"transport": transport}),
                skip_health_check=skip_health_check,
                connect_timeout=timedelta(
                    seconds=min(30, max(0, deadline - monotonic()))
                ),
            )
        return SandboxSync.connect(
            sandbox_id,
            connection_config=config,
            skip_health_check=skip_health_check,
        )

    def make_output(self, fmt: str) -> OutputFormatter:
        """Create and cache the current command-scoped output formatter."""
        formatter = OutputFormatter(
            fmt,
            color=self.resolved_config.get("color", True),
        )
        self.output = formatter
        return formatter

    def close(self) -> None:
        if self._manager is not None:
            self._manager.close()
            self._manager = None
        if self._owned_transport is not None:
            try:
                self._owned_transport.close()
            except Exception:
                pass
            self._owned_transport = None
        self._connection_config = None
