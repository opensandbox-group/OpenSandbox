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

"""Optional OpenTelemetry integration for Server metrics and distributed tracing."""

from opensandbox_server.integrations.otel.metrics import (
    record_http_request_duration,
    record_sandbox_create_duration,
    record_sandbox_operation,
    setup_otel_metrics,
    shutdown_otel_metrics,
)
from opensandbox_server.integrations.otel.tracing import (
    extract_http_context,
    get_tracer,
    inject_grpc_metadata,
    is_tracing_enabled,
    setup_otel_tracing,
    shutdown_otel_tracing,
)

__all__ = [
    "extract_http_context",
    "get_tracer",
    "inject_grpc_metadata",
    "is_tracing_enabled",
    "record_http_request_duration",
    "record_sandbox_create_duration",
    "record_sandbox_operation",
    "setup_otel_metrics",
    "setup_otel_tracing",
    "shutdown_otel_metrics",
    "shutdown_otel_tracing",
]
