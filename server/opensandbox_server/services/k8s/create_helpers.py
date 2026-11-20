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

from __future__ import annotations

import logging
from dataclasses import dataclass
from datetime import datetime
from typing import Callable, Dict, Optional

from opensandbox_server.api.schema import CreateSandboxRequest
from opensandbox_server.config import AppConfig
from opensandbox_server.services.constants import (
    EGRESS_SIGNING_JWK_ANNOTATION,
    EXECD_ACCESS_TOKEN_ENV,
    OPENSANDBOX_EGRESS_MITMPROXY_SSL_INSECURE,
    OPENSANDBOX_EGRESS_SANDBOX_ID,
    OPENSANDBOX_EGRESS_SANDBOX_NAMESPACE,
    OPENSANDBOX_EGRESS_TENANT_NAME,
    SANDBOX_EGRESS_AUTH_TOKEN_METADATA_KEY,
    SANDBOX_SECURE_ACCESS_ANNOTATION_KEY,
    SANDBOX_ID_LABEL,
    SANDBOX_MANUAL_CLEANUP_LABEL,
    SANDBOX_SNAPSHOT_ID_LABEL,
    SNAPSHOT_RESTORE_RUNTIME_GENERATION_ANNOTATION,
    SNAPSHOT_RESTORE_RUNTIME_GENERATION_EXTENSION,
    SNAPSHOT_RESTORE_RUNTIME_UID_ANNOTATION,
    SNAPSHOT_RESTORE_RUNTIME_UID_EXTENSION,
)
from opensandbox_server.services.egress_signing import (
    build_egress_signing_secret_name,
    generate_sidecar_signing_material,
)
from opensandbox_server.services.endpoint_auth import (
    format_secure_access_annotation,
    generate_execd_access_token,
)
from opensandbox_server.services.helpers import (
    _is_truthy,
    apply_execd_isolation_config,
    apply_lifecycle_hooks,
    is_egress_forward_mode,
    split_egress_env,
    scan_detection_egress_env,
    validate_forward_identity_value,
    validate_upstream_proxy_request,
)
from opensandbox_server.services.k8s.windows_profile import is_windows_profile
from opensandbox_server.services.k8s.workload_provider import EgressWorkloadSettings
from opensandbox_server.services.validators import calculate_expiration_or_raise

logger = logging.getLogger(__name__)


@dataclass
class _CreateWorkloadContext:
    labels: Dict[str, str]
    annotations: Dict[str, str]
    expires_at: Optional[datetime]
    resource_limits: Dict[str, str]
    resource_requests: Dict[str, str]
    egress_settings: Optional[EgressWorkloadSettings]
    sandbox_env: Dict[str, Optional[str]]
    egress_signing_private_pem: Optional[str] = None


def _build_create_workload_context(
    app_config: AppConfig,
    request: CreateSandboxRequest,
    sandbox_id: str,
    created_at: datetime,
    egress_token_factory: Callable[[], str],
    *,
    secure_access_key_id: Optional[str] = None,
    execd_token_factory: Callable[[], str] = generate_execd_access_token,
    sandbox_namespace: Optional[str] = None,
    tenant_name: Optional[str] = None,
) -> _CreateWorkloadContext:
    expires_at = None
    if request.timeout is not None:
        expires_at = calculate_expiration_or_raise(created_at, request.timeout)

    labels: Dict[str, str] = {SANDBOX_ID_LABEL: sandbox_id}
    if expires_at is None:
        labels[SANDBOX_MANUAL_CLEANUP_LABEL] = "true"
    if request.snapshot_id:
        labels[SANDBOX_SNAPSHOT_ID_LABEL] = request.snapshot_id
    if request.metadata:
        labels.update(request.metadata)

    annotations: Dict[str, str] = {}
    if request.extensions and request.extensions.get("snapshotType") == "VMSnapshot":
        runtime_uid = request.extensions.get(SNAPSHOT_RESTORE_RUNTIME_UID_EXTENSION)
        runtime_generation = request.extensions.get(SNAPSHOT_RESTORE_RUNTIME_GENERATION_EXTENSION)
        if runtime_uid and runtime_generation:
            annotations[SNAPSHOT_RESTORE_RUNTIME_UID_ANNOTATION] = str(runtime_uid)
            annotations[SNAPSHOT_RESTORE_RUNTIME_GENERATION_ANNOTATION] = str(runtime_generation)
    secure_access_token = None
    if request.secure_access:
        if not secure_access_key_id:
            raise ValueError(
                "secureAccess requires ingress.secure_access signing keys to be configured."
            )
        annotations[SANDBOX_SECURE_ACCESS_ANNOTATION_KEY] = format_secure_access_annotation(
            secure_access_key_id
        )

    egress_auth_token = None
    credential_proxy_enabled = bool(
        request.credential_proxy and request.credential_proxy.enabled
    )
    forward_mode = is_egress_forward_mode(app_config.egress)
    attach_egress = bool(request.network_policy) or forward_mode
    if app_config.egress is not None and app_config.egress.scan_detection.mode != "off" and not attach_egress:
        raise ValueError("sidecar scan detection requires networkPolicy outside forward mode")
    if attach_egress:
        egress_auth_token = egress_token_factory()
        annotations[SANDBOX_EGRESS_AUTH_TOKEN_METADATA_KEY] = egress_auth_token

    resource_limits = {}
    if request.resource_limits and request.resource_limits.root:
        resource_limits = request.resource_limits.root

    resource_requests = {}
    if request.resource_requests and request.resource_requests.root:
        resource_requests = request.resource_requests.root

    sandbox_env, egress_env = split_egress_env(request.env)
    apply_execd_isolation_config(sandbox_env, app_config.runtime.execd_isolation_config)
    if request.secure_access:
        # execd requires a per-sandbox token on every route except /ping and /ready,
        # so peer pods reaching the execd port directly cannot use the sandbox.
        # Providers overwrite this with a hashed verifier when
        # [execd].auth_signing_key_file is configured; otherwise this fallback token
        # keeps direct pod-IP execd access authenticated.
        sandbox_env[EXECD_ACCESS_TOKEN_ENV] = execd_token_factory()
    apply_lifecycle_hooks(sandbox_env, request.lifecycle)

    if credential_proxy_enabled and _is_truthy(
        egress_env.get(OPENSANDBOX_EGRESS_MITMPROXY_SSL_INSECURE)
    ):
        raise ValueError(
            f"'{OPENSANDBOX_EGRESS_MITMPROXY_SSL_INSECURE}' cannot be set when credential proxy is enabled"
        )
    validate_upstream_proxy_request(
        app_config.egress,
        has_network_policy=bool(request.network_policy),
        credential_proxy_enabled=credential_proxy_enabled,
        egress_env=egress_env,
    )
    if forward_mode and is_windows_profile(request.platform):
        raise ValueError(
            'Windows sandbox profile is not supported when egress.mode = "forward": '
            "it requires privileged mode, NET_ADMIN, and NET_RAW"
        )

    if egress_env and not attach_egress:
        dropped_keys = sorted(egress_env.keys())
        logger.warning(
            f"Sandbox {sandbox_id} has OPENSANDBOX_EGRESS_ env vars {dropped_keys} "
            "but no networkPolicy; these variables will be ignored because no "
            "egress sidecar is created"
        )
        egress_env = {}

    egress_settings = None
    egress_signing_private_pem: Optional[str] = None
    if attach_egress:
        egress_config = app_config.egress
        if not egress_config or not egress_config.image:
            raise ValueError(
                'egress.image must be configured when egress.mode = "forward".'
                if forward_mode
                else "egress.image must be configured when networkPolicy is provided."
            )
        validated_namespace: Optional[str] = None
        validated_tenant: Optional[str] = None
        if forward_mode:
            if not validate_forward_identity_value(OPENSANDBOX_EGRESS_SANDBOX_ID, sandbox_id):
                raise ValueError(
                    f'{OPENSANDBOX_EGRESS_SANDBOX_ID} is required when egress.mode = "forward"'
                )
            validated_namespace = validate_forward_identity_value(
                OPENSANDBOX_EGRESS_SANDBOX_NAMESPACE, sandbox_namespace
            )
            if not validated_namespace:
                raise ValueError(
                    f'{OPENSANDBOX_EGRESS_SANDBOX_NAMESPACE} is required on Kubernetes when egress.mode = "forward"'
                )
            validated_tenant = validate_forward_identity_value(
                OPENSANDBOX_EGRESS_TENANT_NAME, tenant_name
            )
        signing_scope = (
            sandbox_namespace
            or (app_config.kubernetes.namespace if app_config.kubernetes else None)
            or "default"
        )
        signing_material = generate_sidecar_signing_material(sandbox_id, scope=signing_scope)
        egress_signing_private_pem = signing_material.private_pem
        annotations[EGRESS_SIGNING_JWK_ANNOTATION] = signing_material.jwk_json
        egress_settings = EgressWorkloadSettings(
            network_policy=request.network_policy,
            image=egress_config.image,
            mode=egress_config.mode,
            auth_token=egress_auth_token,
            credential_proxy_enabled=credential_proxy_enabled,
            env=egress_env,
            scan_env=scan_detection_egress_env(egress_config),
            disable_ipv6=egress_config.disable_ipv6,
            resource_requests=egress_config.requests,
            resource_limits=egress_config.limits,
            otlp_endpoint=egress_config.otlp_endpoint,
            upstream_proxy=egress_config.upstream_proxy,
            dns_upstreams=egress_config.dns_upstreams if forward_mode else None,
            sandbox_namespace=validated_namespace,
            tenant_name=validated_tenant,
            signing_key_secret_name=build_egress_signing_secret_name(
                sandbox_id, incarnation=signing_material.incarnation
            ),
            signing_kid=signing_material.kid,
        )

    return _CreateWorkloadContext(
        labels=labels,
        annotations=annotations,
        expires_at=expires_at,
        resource_limits=resource_limits,
        resource_requests=resource_requests,
        egress_settings=egress_settings,
        sandbox_env=sandbox_env,
        egress_signing_private_pem=egress_signing_private_pem,
    )
