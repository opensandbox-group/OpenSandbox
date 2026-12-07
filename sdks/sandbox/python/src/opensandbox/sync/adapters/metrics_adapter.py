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
Synchronous metrics service adapter implementation.
"""

import logging
from collections.abc import Generator

import httpx

from opensandbox._httpx import build_redirect_client_options
from opensandbox.adapters.converter.exception_converter import (
    ExceptionConverter,
)
from opensandbox.adapters.converter.metrics_model_converter import (
    MetricsModelConverter,
    MetricsStreamParser,
)
from opensandbox.adapters.converter.response_handler import (
    build_api_exception_from_httpx,
    handle_api_error,
    require_parsed,
)
from opensandbox.config.connection_sync import ConnectionConfigSync
from opensandbox.models.sandboxes import SandboxEndpoint, SandboxMetrics
from opensandbox.sync.services.metrics import StreamingMetricsSync
from opensandbox.transport import sse_timeout, streaming_transport

logger = logging.getLogger(__name__)


class MetricsAdapterSync(StreamingMetricsSync):
    WATCH_METRICS_PATH = "/metrics/watch"

    def __init__(
        self, connection_config: ConnectionConfigSync, execd_endpoint: SandboxEndpoint
    ) -> None:
        self.connection_config = connection_config
        self.execd_endpoint = execd_endpoint
        from opensandbox.api.execd import Client

        base_url = f"{self.connection_config.protocol}://{self.execd_endpoint.endpoint}"
        timeout_seconds = self.connection_config.request_timeout.total_seconds()
        timeout = httpx.Timeout(timeout_seconds)
        headers = self.execd_endpoint.build_request_headers(self.connection_config)

        self._client = Client(
            base_url=base_url,
            timeout=timeout,
            follow_redirects=self.connection_config.follow_redirects,
        )
        self._httpx_client = httpx.Client(
            base_url=base_url,
            headers=headers,
            timeout=timeout,
            transport=self.connection_config.transport,
            **build_redirect_client_options(self.connection_config, base_url),
        )
        self._client.set_httpx_client(self._httpx_client)

        sse_headers = {
            **headers,
            "Accept": "text/event-stream",
            "Cache-Control": "no-cache",
        }
        self._sse_client = httpx.Client(
            base_url=base_url,
            headers=sse_headers,
            timeout=sse_timeout(timeout_seconds),
            transport=streaming_transport(self.connection_config.transport),
            **build_redirect_client_options(self.connection_config, base_url),
        )

    def get_metrics(self, sandbox_id: str) -> SandboxMetrics:
        try:
            from opensandbox.api.execd.api.metric import get_metrics
            from opensandbox.api.execd.models import Metrics

            response_obj = get_metrics.sync_detailed(client=self._client)
            handle_api_error(response_obj, "Get metrics")
            parsed = require_parsed(response_obj, Metrics, "Get metrics")
            return MetricsModelConverter.to_sandbox_metrics(parsed)
        except Exception as e:
            logger.debug(f"Failed to get metrics for sandbox {sandbox_id}", exc_info=e)
            raise ExceptionConverter.to_sandbox_exception(e) from e

    def watch_metrics(
        self, sandbox_id: str = ""
    ) -> Generator[SandboxMetrics, None, None]:
        logger.debug(f"Watching sandbox metrics for {sandbox_id}")
        parser = MetricsStreamParser()

        try:
            with self._sse_client.stream("GET", self.WATCH_METRICS_PATH) as response:
                if response.status_code != 200:
                    response.read()
                    logger.debug(
                        "Failed to watch metrics. Status: %s, Body: %s",
                        response.status_code,
                        response.text,
                    )
                    raise build_api_exception_from_httpx(
                        response, "Failed to watch metrics"
                    )

                for line in response.iter_lines():
                    metric = parser.feed_line(line)
                    if metric is not None:
                        yield metric

                trailing = parser.flush()
                if trailing is not None:
                    yield trailing
        except Exception as e:
            logger.debug(
                f"Failed to watch metrics for sandbox {sandbox_id}", exc_info=e
            )
            raise ExceptionConverter.to_sandbox_exception(e) from e
