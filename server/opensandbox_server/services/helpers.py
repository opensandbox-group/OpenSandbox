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

"""
Shared helpers for container-based sandbox services.

These utilities centralize common parsing, filtering, and transformation logic
so multiple container runtimes (docker, kubernetes, etc.) can reuse them.
"""

from __future__ import annotations

import asyncio
from contextvars import copy_context
from datetime import datetime, timezone
from decimal import ROUND_CEILING, Decimal, DecimalException, localcontext
from functools import partial
import inspect
import logging
import math
import re
from typing import Any, Callable, Coroutine, Dict, Optional

import anyio
from fastapi import HTTPException, Request, status
from fastapi.responses import Response

from opensandbox_server.api.schema import (
    CreateSandboxResponse,
    Endpoint,
    ListSandboxesRequest,
    ListSandboxesResponse,
    PaginationInfo,
    PaginationRequest,
    Sandbox,
    SandboxFilter,
    SandboxLifecycle,
)
from opensandbox_server.services.constants import (
    ALLOWED_EGRESS_ENV_VARS,
    EGRESS_ENV_PREFIX,
    EGRESS_UPSTREAM_EXTRA_CA_PATH,
    OPENSANDBOX_EGRESS_DNS_UPSTREAM,
    OPENSANDBOX_EGRESS_MITMPROXY_SSL_INSECURE,
    OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT,
    OPENSANDBOX_EGRESS_MITMPROXY_UPSTREAM_EXTRA_CA,
    OPENSANDBOX_EGRESS_UPSTREAM_PROXY,
    OPENSANDBOX_EGRESS_UPSTREAM_PROXY_AUTH,
    OPENSANDBOX_LIFECYCLE,
    OPEN_SANDBOX_INGRESS_HEADER,
)
from opensandbox_server.config import (
    EGRESS_MODE_FORWARD,
    GATEWAY_ROUTE_MODE_HEADER,
    GATEWAY_ROUTE_MODE_URI,
    GATEWAY_ROUTE_MODE_WILDCARD,
    INGRESS_MODE_GATEWAY,
    EgressConfig,
    EgressUpstreamProxyConfig,
    IngressConfig,
)

logger = logging.getLogger(__name__)

EXECD_ISOLATION_CONFIG_ENV = "EXECD_ISOLATION_CONFIG"

# The amount may be a decimal (``1.5Gi``, ``.5Gi``), as in Kubernetes quantities.
MEMORY_PATTERN = re.compile(r"^\s*(\d+(?:\.\d+)?|\.\d+)([kmgti]i?|[kmgti]?b)?\s*$", re.IGNORECASE)
MEMORY_MULTIPLIERS: Dict[str, int] = {
    "": 1,
    "b": 1,
    "k": 1_000,
    "kb": 1_000,
    "ki": 1024,
    "m": 1_000_000,
    "mb": 1_000_000,
    "mi": 1024**2,
    "g": 1_000_000_000,
    "gb": 1_000_000_000,
    "gi": 1024**3,
    "t": 1_000_000_000_000,
    "tb": 1_000_000_000_000,
    "ti": 1024**4,
}


def parse_memory_limit(value: Optional[str]) -> Optional[int]:
    """Convert memory string (e.g., 512Mi) to bytes."""
    if not value:
        return None
    match = MEMORY_PATTERN.match(value)
    if not match:
        logger.warning(f"Invalid memory limit format '{value}'; ignoring.")
        return None
    amount_text = match.group(1)
    unit = (match.group(2) or "").lower()
    multiplier = MEMORY_MULTIPLIERS.get(unit)
    if not multiplier:
        logger.warning(f"Unsupported memory unit '{unit}'; ignoring.")
        return None
    # Docker HostConfig.Memory and DiskQuota are signed int64. An unbounded
    # Python int is accepted here and then fails inside the daemon as a 500.
    with localcontext() as ctx:
        # Exact product: the multiplier has at most 13 digits.
        ctx.prec = len(amount_text) + 20
        result = Decimal(amount_text) * multiplier
    if result > (1 << 63) - 1:
        logger.warning(f"Memory limit is too large. Got '{value}'. Ignoring.")
        return None
    # Fractional bytes round up, as Kubernetes does.
    return int(result.to_integral_value(rounding=ROUND_CEILING))


def parse_nano_cpus(value: Optional[str]) -> Optional[int]:
    """Convert CPU string (e.g., 500m, 2) to nano_cpus."""
    if not value:
        return None
    cpu_str = value.strip().lower()
    is_millicpu = cpu_str.endswith("m")
    amount = cpu_str[:-1] if is_millicpu else cpu_str
    try:
        # Retain the accepted input grammar and positivity checks of float.
        cpus = float(amount)
        if is_millicpu:
            cpus /= 1000
    except ValueError:
        logger.warning(f"Invalid CPU limit format '{value}'; ignoring.")
        return None
    if not math.isfinite(cpus):
        logger.warning(f"CPU limit must be finite. Got '{value}'. Ignoring.")
        return None
    if cpus <= 0:
        logger.warning(f"CPU limit must be positive. Got '{value}'. Ignoring.")
        return None
    try:
        quantity = Decimal(amount)
        sign, digits, exponent = quantity.as_tuple()
        if not isinstance(exponent, int):
            return None
        # Scaling the exponent directly is exact, even with a small Decimal
        # context precision. Check the bound before converting to an int.
        nano_cpus = Decimal((sign, digits, exponent + (6 if is_millicpu else 9)))
        if nano_cpus >= (1 << 63):
            logger.warning(f"CPU limit is too large. Got '{value}'. Ignoring.")
            return None
        return int(nano_cpus)
    except (DecimalException, ValueError):
        logger.warning(f"Invalid CPU limit format '{value}'; ignoring.")
        return None


def parse_gpu_request(value: Optional[str]) -> Optional[int]:
    """Convert a GPU limit string to a device count.

    ``"all"`` returns ``-1`` (the Docker Engine sentinel for unbounded device
    requests); ``None`` when unset or unparseable.
    """
    if not value:
        return None
    gpu_str = value.strip().lower()
    if gpu_str == "all":
        return -1
    try:
        count = int(gpu_str)
    except ValueError:
        logger.warning(f"Invalid GPU limit format '{value}'; ignoring.")
        return None
    if count <= 0:
        logger.warning(f"GPU limit must be positive. Got '{value}'. Ignoring.")
        return None
    return count


def parse_timestamp(timestamp: Optional[str]) -> datetime:
    """
    Parse RFC3339 timestamp into timezone-aware datetime. Fallback to now.

    Docker often returns RFC3339Nano (up to 9 fractional digits, trailing
    zeros dropped). Python 3.10's datetime.fromisoformat only accepts 3 or 6
    fractional digits, so we truncate or pad the fractional part to 6 digits
    before parsing.
    """
    if not timestamp or timestamp == "0001-01-01T00:00:00Z":
        return datetime.now(timezone.utc)

    normalized = timestamp
    if normalized.endswith("Z"):
        normalized = normalized[:-1] + "+00:00"

    if "." in normalized:
        main, rest = normalized.split(".", 1)
        tz_sep = None
        for sep in ("+", "-"):
            pos = rest.find(sep)
            if pos != -1:
                tz_sep = pos
                break
        if tz_sep is None:
            frac = rest
            tz = ""
        else:
            frac = rest[:tz_sep]
            tz = rest[tz_sep:]
        frac = frac[:6]
        normalized = f"{main}.{frac:0<6}{tz}" if frac else f"{main}{tz}"

    try:
        return datetime.fromisoformat(normalized)
    except ValueError:
        logger.warning(f"Invalid timestamp '{timestamp}'; defaulting to current time.")
        return datetime.now(timezone.utc)


def normalize_external_endpoint_url(endpoint: str, default_scheme: str = "https") -> str:
    """Normalize host or URL to a full URL with an explicit scheme."""
    endpoint = endpoint.strip()
    if endpoint.startswith("http://") or endpoint.startswith("https://"):
        return endpoint
    return f"{default_scheme}://{endpoint}"


def matches_filter(sandbox: Sandbox, filter_: SandboxFilter) -> bool:
    """Apply state/metadata filters to a sandbox instance."""
    if not filter_:
        return True
    if filter_.state:
        desired = {state.lower() for state in filter_.state}
        current_state = (sandbox.status.state or "").lower()
        if current_state not in desired:
            return False
    if filter_.metadata:
        metadata = sandbox.metadata or {}
        for key, value in filter_.metadata.items():
            if metadata.get(key) != value:
                return False
    return True


def build_pagination_info(page: int, page_size: int, total_items: int) -> PaginationInfo:
    """Pagination metadata for one page of a list response."""
    total_pages = math.ceil(total_items / page_size) if page_size > 0 else 0
    return PaginationInfo(
        page=page,
        page_size=page_size,
        total_items=total_items,
        total_pages=total_pages,
        has_next_page=page < total_pages,
    )


def build_list_sandboxes_response(
    sandboxes: list[Sandbox],
    request: ListSandboxesRequest,
) -> ListSandboxesResponse:
    """Filter, sort newest first and paginate sandboxes into a list response."""
    min_utc = datetime.min.replace(tzinfo=timezone.utc)
    filtered = [sandbox for sandbox in sandboxes if matches_filter(sandbox, request.filter)]
    filtered.sort(
        key=lambda s: (
            s.created_at.replace(tzinfo=timezone.utc)
            if s.created_at is not None and s.created_at.tzinfo is None
            else (s.created_at or min_utc)
        ),
        reverse=True,
    )
    pagination = request.pagination or PaginationRequest.model_validate({})
    start = (pagination.page - 1) * pagination.page_size
    return ListSandboxesResponse(
        items=filtered[start : start + pagination.page_size],
        pagination=build_pagination_info(pagination.page, pagination.page_size, len(filtered)),
    )


def format_ingress_endpoint(
    ingress_config: Optional[IngressConfig],
    sandbox_id: str,
    port: int,
    expires_b36: Optional[str] = None,
    signature: Optional[str] = None,
) -> Optional[Endpoint]:
    """
    Build an ingress-based endpoint string for a sandbox.

    When *expires_b36* and *signature* are provided, the endpoint embeds a
    signed route token (OSEP-0011). Otherwise a plain ingress endpoint is returned.

    Returns None when ingress is not in gateway mode.
    """
    if not ingress_config or ingress_config.mode != INGRESS_MODE_GATEWAY:
        return None
    gateway_cfg = ingress_config.gateway
    if gateway_cfg is None:
        return None

    address = gateway_cfg.address
    route_mode = gateway_cfg.route.mode
    is_signed = expires_b36 is not None and signature is not None

    if route_mode == GATEWAY_ROUTE_MODE_WILDCARD:
        base = address[2:] if address.startswith("*.") else address
        if is_signed:
            return Endpoint(endpoint=f"{sandbox_id}-{port}-{expires_b36}-{signature}.{base}")
        return Endpoint(endpoint=f"{sandbox_id}-{port}.{base}")

    if route_mode == GATEWAY_ROUTE_MODE_URI:
        if is_signed:
            return Endpoint(endpoint=f"{address}/{sandbox_id}/{port}/{expires_b36}/{signature}")
        return Endpoint(endpoint=f"{address}/{sandbox_id}/{port}")

    if route_mode == GATEWAY_ROUTE_MODE_HEADER:
        if is_signed:
            header_value = f"{sandbox_id}-{port}-{expires_b36}-{signature}"
        else:
            header_value = f"{sandbox_id}-{port}"
        return Endpoint(
            endpoint=address,
            headers={OPEN_SANDBOX_INGRESS_HEADER: header_value},
        )

    raise RuntimeError(f"Unsupported route mode: {route_mode}")


def split_egress_env(
    env: Optional[Dict[str, Optional[str]]],
) -> tuple[Dict[str, Optional[str]], Dict[str, Optional[str]]]:
    """Split request env into (sandbox_env, egress_env) by OPENSANDBOX_EGRESS_ prefix.

    Only env vars listed in ALLOWED_EGRESS_ENV_VARS are forwarded to the egress
    sidecar.  Any other OPENSANDBOX_EGRESS_ key raises ValueError.
    """
    if not env:
        return {}, {}

    sandbox_env: Dict[str, Optional[str]] = {}
    egress_env: Dict[str, Optional[str]] = {}
    for key, value in env.items():
        if key.startswith(EGRESS_ENV_PREFIX):
            if key not in ALLOWED_EGRESS_ENV_VARS:
                raise ValueError(
                    f"Environment variable '{key}' is not allowed; "
                    f"permitted OPENSANDBOX_EGRESS_ keys: {sorted(ALLOWED_EGRESS_ENV_VARS)}"
                )
            egress_env[key] = value
            if key == OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT:
                sandbox_env[key] = value
        else:
            sandbox_env[key] = value
    return sandbox_env, egress_env


def apply_execd_isolation_config(
    env: dict[str, Optional[str]], config_path: Optional[str]
) -> None:
    """Apply an operator-configured path to the sandbox's environment."""
    if config_path is None:
        return
    # Docker serializes the map as KEY=VALUE, so remove any alternate spelling
    # that would become the same env key at that boundary.
    for key in list(env):
        if key.startswith(f"{EXECD_ISOLATION_CONFIG_ENV}="):
            del env[key]
    env[EXECD_ISOLATION_CONFIG_ENV] = config_path


def apply_lifecycle_hooks(
    env: dict[str, Optional[str]], lifecycle: Optional[SandboxLifecycle]
) -> None:
    # An empty payload would overwrite hooks persisted in the image or snapshot.
    if lifecycle is None or not lifecycle.has_hooks:
        return
    env[OPENSANDBOX_LIFECYCLE] = lifecycle.model_dump_json(
        include={"pre_start", "periodic"}, by_alias=True, exclude_none=True
    )


def _is_truthy(value: Optional[str]) -> bool:
    """Mirror the egress component's constants.IsTruthy."""
    return bool(value) and value.strip().lower() in {"1", "true", "yes", "y", "on"}


def upstream_proxy_egress_env(
    upstream_proxy: Optional[EgressUpstreamProxyConfig],
) -> Dict[str, str]:
    """Env entries injected into the egress sidecar for the configured
    [egress.upstream_proxy]. Empty when no upstream proxy is configured."""
    if upstream_proxy is None:
        return {}
    env = {OPENSANDBOX_EGRESS_UPSTREAM_PROXY: upstream_proxy.url}
    if upstream_proxy.authorization is not None:
        env[OPENSANDBOX_EGRESS_UPSTREAM_PROXY_AUTH] = (
            upstream_proxy.authorization.get_secret_value()
        )
    if (
        upstream_proxy.ca_cert_path is not None
        or upstream_proxy.ca_secret_name is not None
    ):
        env[OPENSANDBOX_EGRESS_MITMPROXY_UPSTREAM_EXTRA_CA] = (
            EGRESS_UPSTREAM_EXTRA_CA_PATH
        )
    return env


def is_egress_forward_mode(egress_config: Optional[EgressConfig]) -> bool:
    """True when [egress] mode = "forward" (OSEP-0030)."""
    return egress_config is not None and egress_config.mode == EGRESS_MODE_FORWARD


def forward_mode_egress_env(egress_config: Optional[EgressConfig]) -> Dict[str, str]:
    """Extra env for the egress sidecar in forward mode (policy DNS upstreams)."""
    if egress_config is None or not is_egress_forward_mode(egress_config) or not egress_config.dns_upstreams:
        return {}
    return {OPENSANDBOX_EGRESS_DNS_UPSTREAM: ",".join(egress_config.dns_upstreams)}


def validate_forward_identity_value(name: str, value: Optional[str]) -> Optional[str]:
    """Validate a forward-mode identity header value (OSEP-0030).

    Values must be empty/None or printable ASCII without whitespace or control
    characters (0x21-0x7E) so they can never inject or split CONNECT headers.
    Mirrors components/egress/pkg/forwarder.ValidateIdentityValue.
    """
    if value is None or value == "":
        return None
    if any(ord(ch) < 0x21 or ord(ch) > 0x7E for ch in value):
        raise ValueError(
            f"{name} must be printable ASCII without whitespace or control characters"
        )
    return value


def validate_upstream_proxy_request(
    egress_config: Optional[EgressConfig],
    *,
    has_network_policy: bool,
    credential_proxy_enabled: bool,
    egress_env: Dict[str, Optional[str]],
) -> None:
    """Reject create requests that cannot be chained through the configured
    [egress.upstream_proxy].

    Chaining only exists inside the transparent mitmproxy path, so a sandbox
    with a networkPolicy must enable transparent MITM, and the ssl-insecure
    escape hatch is refused while a trusted upstream proxy chain is configured.

    In forward mode the gateway is the only policy authority, so local
    networkPolicy, Credential Vault and transparent MITM are rejected.
    """
    if is_egress_forward_mode(egress_config):
        if has_network_policy:
            raise ValueError(
                'networkPolicy is not supported when egress.mode = "forward"; '
                "egress policy is enforced by the upstream gateway"
            )
        if credential_proxy_enabled:
            raise ValueError(
                'credentialProxy is not supported when egress.mode = "forward"'
            )
        for key in (
            OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT,
            OPENSANDBOX_EGRESS_MITMPROXY_SSL_INSECURE,
        ):
            if key in egress_env:
                raise ValueError(
                    f"'{key}' cannot be set when egress.mode = \"forward\""
                )
        return
    if (
        egress_config is None
        or egress_config.upstream_proxy is None
        or not has_network_policy
    ):
        return
    if _is_truthy(egress_env.get(OPENSANDBOX_EGRESS_MITMPROXY_SSL_INSECURE)):
        raise ValueError(
            f"'{OPENSANDBOX_EGRESS_MITMPROXY_SSL_INSECURE}' cannot be set when "
            "egress.upstream_proxy is configured"
        )
    if not (
        credential_proxy_enabled
        or _is_truthy(egress_env.get(OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT))
    ):
        raise ValueError(
            "egress.upstream_proxy is configured, so sandboxes with "
            "networkPolicy must enable transparent MITM: set "
            "credentialProxy.enabled=true or env "
            f"{OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT}=true"
        )


def scan_detection_egress_env(egress_config: Optional[EgressConfig]) -> Dict[str, str]:
    """Trusted settings appended after request env; never extend its allowlist."""
    if egress_config is None or egress_config.scan_detection.mode == "off":
        return {}
    scan = egress_config.scan_detection
    prefix = "OPENSANDBOX_EGRESS_"
    env = {
        prefix + "SCAN_DETECTION": scan.mode,
        prefix + "DROP_TELEMETRY": "sample",
        prefix + "DROP_LOG_RATE": f"{scan.sample_rate}/second",
        prefix + "DROP_COUNTER_POLL": "15s",
        prefix + "SCAN_CANARY_CIDRS": ",".join(scan.canary_cidrs),
        prefix + "SCAN_CANARY_PORTS": ",".join(map(str, scan.canary_ports)),
        prefix + "QUARANTINE_ALLOW_INGRESS_PORTS": ",".join(map(str, scan.allow_ingress_ports)),
        prefix + "QUARANTINE_WEBHOOK": scan.webhook or "",
    }
    for field in ("canary_cidr_hits", "canary_port_hosts", "port_fanout", "ip_fanout"):
        env[prefix + "SCAN_" + field.upper()] = str(getattr(scan, field))
    return env


def validate_scan_docker_host_config(config: Dict[str, Any]) -> None:
    """Check the final workload HostConfig before container creation."""
    if not str(config.get("network_mode", "")).startswith("container:"):
        raise ValueError("quarantine requires the egress sidecar network namespace")
    forbidden = {"NET_ADMIN", "NET_RAW", "ALL", "SYS_ADMIN"}
    added = {cap.upper().removeprefix("CAP_") for cap in config.get("cap_add") or []}
    dropped = {cap.upper().removeprefix("CAP_") for cap in config.get("cap_drop") or []}
    if config.get("privileged") or added & forbidden or not ({"NET_ADMIN", "NET_RAW"} <= dropped or "ALL" in dropped):
        raise ValueError("quarantine requires non-privileged workloads without NET_ADMIN, NET_RAW or SYS_ADMIN")
    if config.get("pid_mode") in ("host",) or str(config.get("pid_mode", "")).startswith("container:"):
        raise ValueError("quarantine requires an isolated workload PID namespace")


async def await_shielded(future: asyncio.Future[Any]) -> Any:
    """Settle an in-flight Future/Task across AnyIO scope and asyncio task cancels."""
    with anyio.CancelScope(shield=True):
        while not future.done():
            try:
                return await asyncio.shield(future)
            except asyncio.CancelledError:
                continue
        return None if future.cancelled() else future.result()


async def _rollback_undelivered_sandbox(service: Any, sandbox_id: str) -> None:
    target = service._backend(sandbox_id) if hasattr(service, "_backend") else service
    fsb_rollback = getattr(target, "_rollback_create_intent", None)
    if inspect.iscoroutinefunction(fsb_rollback):
        await fsb_rollback(target._resolve_namespace(), sandbox_id)
        return
    delete_fn = getattr(target, "delete_sandbox", None)
    if not callable(delete_fn):
        return
    fut = asyncio.get_running_loop().run_in_executor(
        None, copy_context().run, partial(delete_fn, sandbox_id)
    )
    try:
        await await_shielded(fut)
    except HTTPException as exc:
        if exc.status_code != 404:
            logger.warning(f"Failed to roll back unacknowledged sandbox {sandbox_id}: {exc.detail}")
    except Exception as exc:
        logger.warning(f"Failed to roll back unacknowledged sandbox {sandbox_id}: {exc}")


async def run_create_with_disconnect_rollback(
    http_request: Optional[Request],
    service: Any,
    create_fn: Callable[[], Coroutine[Any, Any, CreateSandboxResponse]],
) -> CreateSandboxResponse | Response:
    """Cancel in-flight sandbox creation on client disconnect and roll back any undelivered sandboxId."""
    if http_request is None:
        return await create_fn()
    from opensandbox_server.middleware.date_header import RAW_RECEIVE_SCOPE_KEY
    from opensandbox_server.services.lifecycle_history import (
        publish_lifecycle_history_shape,
        take_lifecycle_history_shape,
    )

    raw_receive = http_request.scope.get(RAW_RECEIVE_SCOPE_KEY, http_request.receive)

    async def _wait_disconnect() -> None:
        while (await raw_receive()).get("type") != "http.disconnect":
            pass

    async def _create_with_audit_shape() -> tuple[CreateSandboxResponse, Any]:
        resp = await create_fn()
        return resp, take_lifecycle_history_shape()

    disconnect_task = asyncio.create_task(_wait_disconnect())
    work_task: asyncio.Task[tuple[CreateSandboxResponse, Any]] | None = None
    try:
        await asyncio.sleep(0)
        if disconnect_task.done():
            return Response(status_code=status.HTTP_408_REQUEST_TIMEOUT)
        work_task = asyncio.create_task(_create_with_audit_shape())
        done, _ = await asyncio.wait({work_task, disconnect_task}, return_when=asyncio.FIRST_COMPLETED)
        if work_task in done and not disconnect_task.done():
            response, audit_shape = work_task.result()
            await asyncio.sleep(0)
            if not disconnect_task.done():
                if audit_shape is not None:
                    publish_lifecycle_history_shape(
                        image_uri=audit_shape.image_uri,
                        resource_limits=audit_shape.resource_limits,
                        artifact_refs=audit_shape.artifact_refs,
                    )
                return response
            await _rollback_undelivered_sandbox(service, response.id)
            return Response(status_code=status.HTTP_408_REQUEST_TIMEOUT)
        if not work_task.done():
            work_task.cancel()
        try:
            response, _ = await work_task
        except (asyncio.CancelledError, Exception):
            pass
        else:
            await _rollback_undelivered_sandbox(service, response.id)
        return Response(status_code=status.HTTP_408_REQUEST_TIMEOUT)
    finally:
        if not disconnect_task.done():
            disconnect_task.cancel()
        await asyncio.gather(disconnect_task, return_exceptions=True)
        if work_task is not None and not work_task.done():
            work_task.cancel()
            try:
                await await_shielded(work_task)
            except (asyncio.CancelledError, Exception):
                pass


__all__ = [
    "EXECD_ISOLATION_CONFIG_ENV",
    "apply_execd_isolation_config",
    "apply_lifecycle_hooks",
    "await_shielded",
    "build_list_sandboxes_response",
    "build_pagination_info",
    "format_ingress_endpoint",
    "forward_mode_egress_env",
    "is_egress_forward_mode",
    "matches_filter",
    "normalize_external_endpoint_url",
    "parse_gpu_request",
    "parse_memory_limit",
    "parse_nano_cpus",
    "parse_timestamp",
    "run_create_with_disconnect_rollback",
    "scan_detection_egress_env",
    "split_egress_env",
    "upstream_proxy_egress_env",
    "validate_forward_identity_value",
    "validate_scan_docker_host_config",
    "validate_upstream_proxy_request",
]
