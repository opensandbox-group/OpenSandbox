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

"""OpenTelemetry distributed tracing setup and W3C Trace Context helpers."""

from __future__ import annotations

import logging
import os
from collections.abc import Iterable
from typing import TYPE_CHECKING, Optional, Union
from urllib.parse import urlsplit, urlunsplit

from opentelemetry import propagate, trace
from opentelemetry.context import Context
from opentelemetry.sdk.resources import Resource
from opentelemetry.sdk.trace import TracerProvider as SDKTracerProvider
from opentelemetry.sdk.trace.export import BatchSpanProcessor
from opentelemetry.trace.propagation.tracecontext import TraceContextTextMapPropagator

if TYPE_CHECKING:
    from opensandbox_server.config import OtelConfig

logger = logging.getLogger(__name__)

_INSTRUMENTATION_NAME = "opensandbox.server"
# Match fast-sandbox's wire contract: W3C Trace Context (traceparent/tracestate) only.
W3C_PROPAGATOR = TraceContextTextMapPropagator()
_W3C_HEADER_KEYS = frozenset({"traceparent", "tracestate"})

_NOOP_TRACER = trace.NoOpTracer()
_tracer_provider: Optional[SDKTracerProvider] = None
_tracer: Optional[trace.Tracer] = None


def _env_tracing_disabled() -> bool:
    return (
        os.getenv("OTEL_SDK_DISABLED", "").strip().lower() == "true"
        or os.getenv("OTEL_TRACES_EXPORTER", "").strip().lower() == "none"
    )


_KNOWN_SIGNAL_SUFFIXES = ("/v1/metrics", "/v1/traces")


def resolve_otlp_http_endpoint(
    configured_endpoint: Optional[str],
    signal_path: str,
) -> Optional[str]:
    """Resolve a per-signal OTLP/HTTP URL from a shared [otel].endpoint value.

    Python's OTLP HTTP exporters use an explicit ``endpoint=...`` argument
    verbatim (without appending ``/v1/metrics`` or ``/v1/traces`` as they do
    for ``OTEL_EXPORTER_OTLP_ENDPOINT``). Normalizing a base URL here allows
    one shared ``[otel].endpoint`` (e.g. ``http://collector:4318``) to serve
    both metrics and traces while staying backward-compatible with existing
    configs that already include ``/v1/metrics``.
    """
    raw = (configured_endpoint or "").strip()
    if not raw:
        return None
    parsed = urlsplit(raw)
    path = parsed.path.rstrip("/")
    if path.endswith(signal_path):
        return raw
    for suffix in _KNOWN_SIGNAL_SUFFIXES:
        if path.endswith(suffix):
            path = path[: -len(suffix)]
            break
    new_path = f"{path}{signal_path}"
    return urlunsplit((parsed.scheme, parsed.netloc, new_path, parsed.query, parsed.fragment))


def _resolve_traces_config(config: OtelConfig) -> tuple[bool, Optional[str]]:
    """Resolve whether trace export should start and any explicit exporter endpoint.

    ``config.enabled`` is the master switch for OpenTelemetry export. When true,
    tracing is enabled unless disabled via standard OTEL env switches
    (``OTEL_SDK_DISABLED=true`` / ``OTEL_TRACES_EXPORTER=none``).
    """
    if not config.enabled or _env_tracing_disabled():
        return False, None

    # Let OTLPSpanExporter consume an explicit traces-specific env var directly.
    if os.getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "").strip():
        return True, None

    return True, resolve_otlp_http_endpoint(config.endpoint, "/v1/traces")


def setup_otel_tracing(config: OtelConfig) -> None:
    """Configure OTLP HTTP trace export when enabled; otherwise keep tracing noop."""
    global _tracer_provider, _tracer

    if _tracer_provider is not None:
        shutdown_otel_tracing()

    enabled, endpoint = _resolve_traces_config(config)
    if not enabled:
        _tracer_provider = None
        _tracer = None
        logger.info(
            "OpenTelemetry trace export disabled; W3C trace context passthrough remains active"
        )
        return

    propagate.set_global_textmap(W3C_PROPAGATOR)

    try:
        from opentelemetry.exporter.otlp.proto.http.trace_exporter import (
            OTLPSpanExporter,
        )
    except ImportError as exc:  # pragma: no cover
        raise RuntimeError(
            "opentelemetry-exporter-otlp-proto-http is required when OTEL tracing is enabled"
        ) from exc

    exporter_kwargs = {}
    if endpoint:
        exporter_kwargs["endpoint"] = endpoint

    exporter = OTLPSpanExporter(**exporter_kwargs)
    service_name = os.getenv("OTEL_SERVICE_NAME", "").strip() or config.service_name
    resource = Resource.create({"service.name": service_name})
    provider = SDKTracerProvider(resource=resource)
    provider.add_span_processor(BatchSpanProcessor(exporter))

    current = trace.get_tracer_provider()
    if isinstance(current, SDKTracerProvider):
        logger.warning(
            "A global TracerProvider is already installed; opensandbox will export "
            "traces via its own provider and will not replace the global one"
        )
    else:
        trace.set_tracer_provider(provider)

    # Always bind spans to *this* provider so export uses our OTLP processor,
    # even when set_tracer_provider() cannot override a preexisting global provider.
    _tracer_provider = provider
    _tracer = provider.get_tracer(_INSTRUMENTATION_NAME)
    logger.info(
        f"OpenTelemetry tracing enabled (service={service_name}, "
        f"endpoint={endpoint or '(default from OTEL_EXPORTER_OTLP_* env)'})"
    )


def shutdown_otel_tracing() -> None:
    """Flush and shut down the configured TracerProvider if any."""
    global _tracer_provider, _tracer
    provider = _tracer_provider
    _tracer_provider = None
    _tracer = None
    if provider is None:
        return
    try:
        provider.shutdown()
    except Exception:
        logger.exception("Failed to shut down OpenTelemetry TracerProvider")


def is_tracing_enabled() -> bool:
    """Return True when an active server TracerProvider is installed."""
    return _tracer is not None


def get_tracer() -> trace.Tracer:
    """Return the active server tracer, or a noop tracer when export is disabled."""
    return _tracer if _tracer is not None else _NOOP_TRACER


def extract_http_context(headers: Iterable[tuple[bytes, bytes]]) -> Context:
    """Extract W3C traceparent/tracestate from raw ASGI headers."""
    carrier: dict[str, str] = {}
    for raw_key, raw_value in headers:
        key = raw_key.decode("latin-1").lower()
        if key in _W3C_HEADER_KEYS and key not in carrier:
            carrier[key] = raw_value.decode("latin-1").strip()
    if not carrier:
        return Context()
    return W3C_PROPAGATOR.extract(carrier)


GrpcMetadataItem = tuple[str, Union[str, bytes]]


def inject_grpc_metadata(
    metadata: Optional[Iterable[GrpcMetadataItem]] = None,
    context: Optional[Context] = None,
) -> list[GrpcMetadataItem]:
    """Inject active W3C traceparent/tracestate into lowercase gRPC metadata tuples."""
    carrier: dict[str, str] = {}
    W3C_PROPAGATOR.inject(carrier, context=context)
    base: list[GrpcMetadataItem] = list(metadata or ())
    if not carrier:
        return base

    merged: list[GrpcMetadataItem] = [
        (k, v) for k, v in base if k.lower() not in _W3C_HEADER_KEYS
    ]
    for key, value in carrier.items():
        merged.append((key.lower(), value))
    return merged
