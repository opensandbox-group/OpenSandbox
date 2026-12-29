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

import asyncio
import inspect
import logging
import os
from contextlib import asynccontextmanager
from typing import Any, Callable

import httpx
from fastapi import FastAPI, Request, status
from fastapi.exceptions import RequestValidationError
from fastapi.middleware.cors import CORSMiddleware
from fastapi.responses import JSONResponse
from starlette.exceptions import HTTPException as StarletteHTTPException
from starlette.types import ASGIApp

from opensandbox_server.config import AppConfig, KubernetesRuntimeConfig, load_config
from opensandbox_server.integrations.idle_pause import start_idle_pause_sweeper
from opensandbox_server.integrations.renew_intent import start_renew_intent_consumer
from opensandbox_server.logging_config import configure_logging
from opensandbox_server.startup_guard import api_key_confirm
from opensandbox_server.tenants import (
    validate_tenant_config,
    validate_tenant_namespaces_on_startup,
    TenantProvider,
)

# The deployed package version, resolved at runtime from installed metadata.
# Exposed via GET /version (not /openapi.json). Mirrors
# cli/src/opensandbox_cli/__init__.py; falls back when the package metadata is
# unavailable (e.g. running from a source checkout without install).
try:
    from importlib.metadata import version as _pkg_version

    __version__ = _pkg_version("opensandbox-server")
except Exception:
    __version__ = "0.0.0-dev"

# info.version in /openapi.json and /docs is the API *contract* version, not the
# package/release version. Keep it in sync with specs/sandbox-lifecycle.yml
# (info.version); specs/* are the public contract source of truth (AGENTS.md).
API_CONTRACT_VERSION = "0.1.0"

# Load configuration before initializing routers/middleware
app_config = load_config()
_log_config = configure_logging(app_config.log)
validate_tenant_config(app_config)


def _get_shared_k8s_client(k8s_cfg: KubernetesRuntimeConfig | None = None):
    """Return sandbox_service's K8sClient when available, else build one on demand."""
    from opensandbox_server.services.k8s.client import K8sClient

    active_service = globals().get("sandbox_service")
    k8s_service = getattr(active_service, "_kubernetes", active_service)
    k8s_client = getattr(k8s_service, "k8s_client", None)
    if k8s_client is not None:
        return k8s_client
    effective_cfg = k8s_cfg or app_config.kubernetes or KubernetesRuntimeConfig()
    return K8sClient(effective_cfg)


def _build_tenant_provider(config: AppConfig) -> TenantProvider | None:
    if config.tenants is None:
        return None
    if config.tenants.provider == "http":
        from opensandbox_server.tenants.http_provider import (
            HTTPTenantProvider,
            HTTPTenantProviderConfig,
        )

        assert config.tenants.endpoint is not None
        http_cfg = HTTPTenantProviderConfig(
            endpoint=config.tenants.endpoint,
            max_stale_seconds=config.tenants.max_stale_seconds,
            timeout_seconds=config.tenants.timeout_seconds,
            auth_header=config.tenants.auth_header,
            auth_token=config.tenants.auth_token,
        )
        return HTTPTenantProvider(http_cfg)
    if config.tenants.provider == "configmap":
        from opensandbox_server.tenants.configmap_provider import ConfigMapTenantProvider

        return ConfigMapTenantProvider(
            core_v1_api_factory=lambda: _get_shared_k8s_client(config.kubernetes).get_core_v1_api(),
            max_stale_seconds=config.tenants.max_stale_seconds,
        )
    from opensandbox_server.tenants.file_provider import FileTenantProvider

    return FileTenantProvider()


tenant_provider: TenantProvider | None = _build_tenant_provider(app_config)


def _idle_pause_namespaces() -> list[str]:
    """Configured Kubernetes namespace (or 'default' in single-tenant mode) plus tenant namespaces."""
    configured_namespace = (
        (app_config.kubernetes.namespace or "").strip()
        if app_config.kubernetes is not None
        else ""
    )
    if tenant_provider is None:
        return [configured_namespace or "default"]

    namespaces: list[str] = []
    if configured_namespace:
        namespaces.append(configured_namespace)
    for entry in tenant_provider.list_tenants():
        if entry.namespace and entry.namespace not in namespaces:
            namespaces.append(entry.namespace)
    return namespaces

from opensandbox_server.api.diagnostics import router as diagnostics_router  # noqa: E402
from opensandbox_server.api.metrics import router as metrics_router  # noqa: E402
from opensandbox_server.api.pool import router as pool_router  # noqa: E402
from opensandbox_server.api.lifecycle import router, sandbox_service, snapshot_service  # noqa: E402
from opensandbox_server.api.proxy import router as proxy_router  # noqa: E402
from opensandbox_server.api.network_policy import router as policy_router  # noqa: E402
from opensandbox_server.api.credential_vault import router as credential_vault_router  # noqa: E402
from opensandbox_server.api.jwks import router as jwks_router  # noqa: E402
from opensandbox_server.api.templates import router as templates_router  # noqa: E402
from opensandbox_server.integrations.otel import (  # noqa: E402
    setup_otel_metrics,
    setup_otel_tracing,
    shutdown_otel_metrics,
    shutdown_otel_tracing,
)
from opensandbox_server.integrations.renew_intent.proxy_renew import ProxyRenewCoordinator  # noqa: E402
from opensandbox_server.middleware.auth import AuthMiddleware  # noqa: E402
from opensandbox_server.middleware.concurrency_limit import (  # noqa: E402
    ConcurrencyLimitMiddleware,
)
from opensandbox_server.middleware.date_header import DateHeaderMiddleware  # noqa: E402
from opensandbox_server.middleware.http_metrics import HttpMetricsMiddleware  # noqa: E402
from opensandbox_server.middleware.http_tracing import HttpTracingMiddleware  # noqa: E402
from opensandbox_server.middleware.request_id import (  # noqa: E402
    RequestIdMiddleware,
    X_REQUEST_ID_HEADER,
)
from opensandbox_server.repositories.lifecycle_history.factory import (  # noqa: E402
    close_lifecycle_history_repository,
)
from opensandbox_server.repositories.snapshots.factory import close_snapshot_repository  # noqa: E402
from opensandbox_server.repositories.snapshots.factory import close_snapshot_repositories  # noqa: E402
from opensandbox_server.services.lifecycle_history import (  # noqa: E402
    drain_lifecycle_history_renewals,
)
from opensandbox_server.services.constants import (  # noqa: E402
    OPEN_SANDBOX_ORIGIN_HEADER,
    SandboxErrorCodes,
)
from opensandbox_server.services.extension_service import require_extension_service  # noqa: E402
from opensandbox_server.services.runtime_resolver import (  # noqa: E402
    SecureRuntimeResolver,
    validate_secure_runtime_on_startup,
)

logger = logging.getLogger(__name__)


class _DateHeaderFastAPI(FastAPI):
    """Keep Date handling outside Starlette's server error middleware."""

    def build_middleware_stack(self) -> ASGIApp:
        return DateHeaderMiddleware(super().build_middleware_stack())


async def _shutdown_lifespan_resources(app: FastAPI) -> None:
    """Tear down background workers, services, repositories, and HTTP clients safely."""
    from opensandbox_server.api.templates import close_template_service  # noqa: E402

    async def _run_step(label: str, fn: Callable[[], Any]) -> None:
        try:
            res = fn()
            if inspect.isawaitable(res):
                await res
        except Exception:
            logger.exception(f"Lifespan shutdown step failed: {label}")

    idle_sweeper = getattr(app.state, "idle_pause_sweeper", None)
    if idle_sweeper is not None:
        await _run_step("idle_pause_sweeper.stop", idle_sweeper.stop)
    consumer = getattr(app.state, "renew_intent_consumer", None)
    if consumer is not None:
        await _run_step("renew_intent_consumer.stop", consumer.stop)
    await _run_step("shutdown_otel_tracing", shutdown_otel_tracing)
    await _run_step("shutdown_otel_metrics", shutdown_otel_metrics)
    aclose = getattr(sandbox_service, "aclose", None)
    if inspect.iscoroutinefunction(aclose):
        await _run_step("sandbox_service.aclose", aclose)
    else:
        await _run_step("sandbox_service.close", sandbox_service.close)
    await _run_step("snapshot_service.close", snapshot_service.close)
    await _run_step("close_snapshot_repository", close_snapshot_repository)
    await _run_step("close_snapshot_repositories", close_snapshot_repositories)
    await _run_step("drain_lifecycle_history_renewals", drain_lifecycle_history_renewals)
    await _run_step("close_lifecycle_history_repository", close_lifecycle_history_repository)
    await _run_step("close_template_service", close_template_service)
    if tenant_provider is not None:
        await _run_step("tenant_provider.close", tenant_provider.close)
    http_client = getattr(app.state, "http_client", None)
    if http_client is not None:
        await _run_step("http_client.aclose", http_client.aclose)


@asynccontextmanager
async def lifespan(app: FastAPI):
    if tenant_provider is None:
        try:
            api_key_confirm(configured_api_key=app_config.server.api_key)
        except Exception as exc:
            logger.error(f"API key startup confirmation failed: {exc}")
            os._exit(1)

    if tenant_provider is not None:
        try:
            tenant_provider.start()
        except Exception as exc:
            logger.error(f"Tenant provider startup failed: {exc}")
            os._exit(1)
        sandbox_service.set_tenant_provider(tenant_provider)

        if app_config.runtime.type == "kubernetes":
            # OSEP-0014: the Kubernetes backend validates every enumerable
            # tenant namespace before serving traffic.
            try:
                core_v1_api = _get_shared_k8s_client(app_config.kubernetes).get_core_v1_api()
                await asyncio.to_thread(
                    validate_tenant_namespaces_on_startup,
                    tenant_provider,
                    core_v1_api,
                )
            except Exception as exc:
                logger.error(f"Tenant namespace validation failed: {exc}")
                tenant_provider.close()
                os._exit(1)

    from anyio.to_thread import current_default_thread_limiter

    current_default_thread_limiter().total_tokens = app_config.server.thread_pool_size

    # Bound TCP connect separately so unreachable/evicted backends fail fast
    # instead of stalling ~127s on kernel SYN retries and holding pool slots.
    # Ignore host HTTP(S)_PROXY / ALL_PROXY env vars so internal sandbox and
    # sidecar hops never traverse external proxies or require optional socksio.
    app.state.http_client = httpx.AsyncClient(
        timeout=httpx.Timeout(180.0, connect=10.0),
        trust_env=False,
    )

    try:
        docker_client = None
        k8s_client = None
        runtime_type = app_config.runtime.type
        secure_runtime_enabled = SecureRuntimeResolver(app_config).is_enabled()

        try:
            if secure_runtime_enabled and runtime_type == "docker":
                import docker

                docker_client = docker.from_env()
                logger.info("Validating secure runtime for Docker backend")
            elif secure_runtime_enabled and runtime_type == "kubernetes":
                k8s_client = _get_shared_k8s_client(app_config.kubernetes)
                logger.info("Validating secure runtime for Kubernetes backend")

            await validate_secure_runtime_on_startup(
                app_config,
                docker_client=docker_client,
                k8s_client=k8s_client,
            )
        except Exception as exc:
            logger.error(f"Secure runtime validation failed: {exc}")
            raise
        finally:
            if docker_client is not None:
                try:
                    docker_client.close()
                except Exception:
                    logger.debug("Failed to close temporary startup Docker client", exc_info=True)

        # Initialize OTel providers before starting background workers so early
        # metrics/spans bind to the active MeterProvider/TracerProvider.
        setup_otel_metrics(app_config.otel)
        setup_otel_tracing(app_config.otel)

        ext = require_extension_service(sandbox_service)
        app.state.renew_intent_consumer = await start_renew_intent_consumer(
            app_config,
            sandbox_service,
            ext,
        )

        app.state.proxy_renew_coordinator = ProxyRenewCoordinator(
            app_config,
            app.state.renew_intent_consumer,
        )

        if app_config.automation.idle_pause.enabled:
            # Namespace list is re-resolved by the sweeper every sweep.
            app.state.idle_pause_sweeper = await start_idle_pause_sweeper(
                app_config,
                sandbox_service,
                namespace_resolver=_idle_pause_namespaces,
            )
        else:
            app.state.idle_pause_sweeper = None

        if app_config.runtime.type == "kubernetes":
            snapshot_service.start_reconcile()
        yield
    finally:
        await _shutdown_lifespan_resources(app)


app = _DateHeaderFastAPI(
    title="OpenSandbox Lifecycle API",
    version=API_CONTRACT_VERSION,
    description="The Sandbox Lifecycle API coordinates how untrusted workloads are created, "
                "executed, paused, resumed, and finally disposed.",
    docs_url="/docs",
    redoc_url="/redoc",
    lifespan=lifespan,
)

app.state.config = app_config
app.state.tenant_provider = tenant_provider


def _build_jwks_service():
    from opensandbox_server.services.jwks import (
        JWKSService,
        build_k8s_secret_reader,
        build_sidecar_only_jwks_service,
    )

    k8s_cfg = app_config.kubernetes
    has_pool_secrets = bool(k8s_cfg and k8s_cfg.egress_signing_key_secrets)
    has_egress = app_config.egress is not None
    if not has_pool_secrets and not has_egress:
        return None
    if has_pool_secrets and k8s_cfg is not None:
        namespace = k8s_cfg.namespace or "default"
        cached_reader = None

        def lazy_secret_reader(name: str):
            nonlocal cached_reader
            if cached_reader is None:
                k8s_client = _get_shared_k8s_client(k8s_cfg)
                cached_reader = build_k8s_secret_reader(k8s_client.get_core_v1_api(), namespace)
            return cached_reader(name)

        service = JWKSService(
            secret_names=k8s_cfg.egress_signing_key_secrets,
            reader=lazy_secret_reader,
            sidecar_reader=sandbox_service.get_egress_signing_jwk,
        )
    else:
        service = build_sidecar_only_jwks_service(sandbox_service.get_egress_signing_jwk)
    sandbox_service.set_jwks_invalidator(service.invalidate_sandbox)
    return service


app.state.jwks_service = _build_jwks_service()

# User middleware run in reverse order of addition: last added = first to run.
# DateHeaderMiddleware wraps the complete stack, including ServerErrorMiddleware.
# Add auth and CORS first so they run after RequestIdMiddleware.
app.add_middleware(AuthMiddleware, config=app_config, tenant_provider=tenant_provider)
app.add_middleware(
    CORSMiddleware,
    allow_origins=app_config.server.cors_allow_origins,
    allow_credentials=app_config.server.cors_allow_credentials,
    allow_methods=["*"],
    allow_headers=["*"],
    expose_headers=[OPEN_SANDBOX_ORIGIN_HEADER, X_REQUEST_ID_HEADER],
)
# HttpTracingMiddleware runs inside RequestIdMiddleware (so request_id is
# available as a span attribute) and outside CORS/AuthMiddleware (so auth
# rejections are traced and inbound traceparent is attached for all routes).
app.add_middleware(HttpTracingMiddleware)
# RequestIdMiddleware wraps auth, CORS, and tracing so every response (including
# 401 from AuthMiddleware) gets X-Request-ID and logs have request_id in context.
app.add_middleware(RequestIdMiddleware)
# ConcurrencyLimitMiddleware enforces server.limit_concurrency at the ASGI layer
# (outside BaseHTTPMiddleware/auth to shed bursts cheaply, inside HttpMetricsMiddleware
# so 503 rejections are recorded) while exempting /health and /version probes.
if app_config.server.limit_concurrency is not None:
    app.add_middleware(
        ConcurrencyLimitMiddleware,
        limit=app_config.server.limit_concurrency,
    )
# HttpMetricsMiddleware is the outermost user middleware so auth failures and
# other early responses are included. Unmatched routes use the bounded "unknown" label.
app.add_middleware(HttpMetricsMiddleware)

# Include API routes at root and versioned prefix.
# IMPORTANT: non-proxy routers MUST be registered before proxy_router
# because proxy_router contains catch-all routes that would swallow diagnostics paths.
app.include_router(router)
app.include_router(diagnostics_router)
app.include_router(pool_router)
app.include_router(templates_router)
app.include_router(proxy_router)
app.include_router(policy_router)
app.include_router(credential_vault_router)
app.include_router(jwks_router)
app.include_router(router, prefix="/v1")
app.include_router(diagnostics_router, prefix="/v1")
app.include_router(pool_router, prefix="/v1")
app.include_router(templates_router, prefix="/v1")
app.include_router(metrics_router, prefix="/v1")
app.include_router(proxy_router, prefix="/v1")
app.include_router(policy_router, prefix="/v1")
app.include_router(credential_vault_router, prefix="/v1")
app.include_router(jwks_router, prefix="/v1")

DEFAULT_ERROR_CODE = "GENERAL::UNKNOWN_ERROR"
DEFAULT_ERROR_MESSAGE = "An unexpected error occurred."


def _normalize_error_detail(detail: Any) -> dict[str, str]:
    """
    Ensure HTTP errors always conform to {"code": "...", "message": "..."}.
    """
    if isinstance(detail, dict):
        code = detail.get("code") or DEFAULT_ERROR_CODE
        message = detail.get("message") or DEFAULT_ERROR_MESSAGE
        return {"code": code, "message": message}
    message = str(detail) if detail else DEFAULT_ERROR_MESSAGE
    return {"code": DEFAULT_ERROR_CODE, "message": message}


# Registered on Starlette's base class so framework-raised errors (unknown
# route 404, 405, malformed body 400) also get the standard error schema.
@app.exception_handler(StarletteHTTPException)
async def sandbox_http_exception_handler(request: Request, exc: StarletteHTTPException):
    """
    Flatten FastAPI HTTPException payload to the standard error schema.
    """
    content = _normalize_error_detail(exc.detail)
    return JSONResponse(
        status_code=exc.status_code,
        content=content,
        headers=exc.headers,
    )


def _format_validation_error(error: dict[str, Any]) -> str:
    """Render one pydantic error as ``body.items[0].name: <msg>``."""
    loc = tuple(error.get("loc", ()))
    if error.get("type") == "json_invalid":
        # The trailing int is a character offset into the body, not a list index.
        loc = loc[:1]
    location = ""
    for part in loc:
        if isinstance(part, int):
            location += f"[{part}]"
        else:
            location += f".{part}" if location else str(part)
    message = error.get("msg") or "Invalid value"
    return f"{location}: {message}" if location else message


@app.exception_handler(RequestValidationError)
async def request_validation_exception_handler(
    request: Request, exc: RequestValidationError
):
    """
    Return validation errors as the spec's 400 ErrorResponse.

    Only each error's location and message are used: pydantic v2 error entries
    also carry ``input`` (the whole submitted object) and ``ctx``, which on
    Credential Vault bodies would echo write-only credential values back to the
    caller (and any intermediate logging).
    """
    message = "; ".join(_format_validation_error(error) for error in exc.errors())
    return JSONResponse(
        status_code=400,
        content={
            "code": SandboxErrorCodes.INVALID_PARAMETER,
            "message": message or "The request was invalid or malformed.",
        },
    )


_build_openapi = app.openapi


def _openapi_without_validation_422() -> dict[str, Any]:
    """
    Document request validation failures as 400 ErrorResponse, as returned at runtime.

    FastAPI adds a 422 HTTPValidationError response to every operation that has
    parameters or a body; the handler above never sends it.
    """
    if app.openapi_schema is not None:
        return app.openapi_schema
    schema = _build_openapi()
    for path_item in schema.get("paths", {}).values():
        for operation in path_item.values():
            responses = operation.get("responses", {})
            # Transparent proxy routes already cover every status with "default".
            if responses.pop("422", None) is not None and "default" not in responses:
                # Routes that declare their own 400 usually give only a description.
                bad_request = responses.setdefault(
                    "400", {"description": "The request was invalid or malformed"}
                )
                bad_request.setdefault(
                    "content",
                    {"application/json": {"schema": {"$ref": "#/components/schemas/ErrorResponse"}}},
                )
    schemas = schema.get("components", {}).get("schemas", {})
    schemas.pop("HTTPValidationError", None)
    schemas.pop("ValidationError", None)
    return schema


app.openapi = _openapi_without_validation_422  # type: ignore[method-assign]


@app.exception_handler(RuntimeError)
async def runtime_error_exception_handler(request: Request, exc: RuntimeError) -> JSONResponse:
    """
    Convert unhandled provider RuntimeErrors into the standard error schema.
    """
    logger.error(
        "Unhandled RuntimeError on %s %s: %s",
        request.method,
        request.url.path,
        exc,
        exc_info=True,
    )
    content = _normalize_error_detail(str(exc))
    return JSONResponse(
        status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
        content=content,
    )


@app.exception_handler(Exception)
async def sandbox_unhandled_exception_handler(request: Request, exc: Exception):
    """
    Catch-all for unhandled exceptions: the API contract declares JSON
    ErrorResponse bodies on 500, and SDK clients parse every non-2xx body as
    JSON.
    """
    logger.exception(
        "Unhandled exception serving %s %s", request.method, request.url.path
    )
    return JSONResponse(
        status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
        content=_normalize_error_detail(DEFAULT_ERROR_MESSAGE),
    )


@app.get("/health")
async def health_check():
    """Health check endpoint."""
    return {"status": "healthy"}


@app.get("/version")
async def version_info():
    """Return the deployed server package version (resolved from installed metadata)."""
    return {"version": __version__}


if __name__ == "__main__":
    import uvicorn

    uvicorn.run(
        "opensandbox_server.main:app",
        host=app_config.server.host,
        port=app_config.server.port,
        reload=False,
        log_config=_log_config,
        timeout_keep_alive=app_config.server.timeout_keep_alive,
        backlog=app_config.server.backlog,
        loop=app_config.server.loop,
        http=app_config.server.http,
        date_header=False,
        timeout_graceful_shutdown=app_config.server.timeout_graceful_shutdown,
    )
