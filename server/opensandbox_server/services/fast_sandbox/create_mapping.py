# pyright: reportAttributeAccessIssue=false
# protobuf-generated modules expose dynamic attributes.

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

"""Map OpenSandbox CreateSandboxRequest into FastPath v2 CreateSandboxRequest.

The fsb backend accepts a strict subset of the public create contract.
Unsupported fields are rejected with a clear error instead of being silently
ignored.
"""

from __future__ import annotations

import decimal
import json
import re
from datetime import datetime, timezone
from typing import Optional

from opensandbox_server.api.schema import CreateSandboxRequest
from opensandbox_server.services.fast_sandbox.network_policy import normalized_policy
from opensandbox_server.services.fast_sandbox.generated import (
    fastpath_pb2 as pb2,
)

# The egress binding input seeded for a sandbox created without a
# networkPolicy: default-allow (behavior identical to a policy-less
# sandbox) — the binding's point is subject registration, not enforcement.
DEFAULT_ALLOW_POLICY = {"defaultAction": "allow", "egress": []}

SUPPORTED_EXTENSION_KEYS = frozenset({"poolRef"})

MAX_RUNTIME_INIT_INPUT_BYTES = 64 * 1024
# Keep aligned with execd's ExecdConfigEnvBlacklist and template init flags.
RUNTIME_INIT_RESERVED_ENVS = frozenset({
    "EXECD_ACCESS_TOKEN", "EXECD_INIT", "EXECD_RUNTIME_INIT", "EXECD_INIT_AUTH",
    "EXECD_ISOLATION_CONFIG", "EXECD_LIFECYCLE_CONFIG", "OPENSANDBOX_LIFECYCLE",
    "EXECD_ENVS", "JUPYTER_HOST", "JUPYTER_TOKEN",
})

#: FastPath CreateSandboxRequest has no nullable timeout; fsb requires an explicit one.
ERROR_TIMEOUT_REQUIRED = (
    "timeout is required on fsb: fast-sandbox persists an absolute "
    "expires_at in the first Create write and has no non-expiring sandboxes."
)


class UnsupportedFieldError(ValueError):
    """A CreateSandboxRequest field cannot be honored by the fsb backend."""

    def __init__(self, field: str, reason: str):
        super().__init__(f"{field}: {reason}")
        self.field = field
        self.reason = reason


def resolve_pool_ref(request: CreateSandboxRequest, fastpath_resource_pool: str) -> str:
    """The SandboxPool a create targets, before the request is mapped.

    Normalized so a whitespace-only poolRef selects the default pool instead
    of an invalid one, and a padded name never reaches FastPath as-is. The
    service resolves the pool snapshot through the same rule the mapping uses
    for ``CreateSandboxRequest.pool_ref``.
    """
    pool_ref = ((request.extensions or {}).get("poolRef") or "").strip()
    return pool_ref or fastpath_resource_pool


def map_create_request(
    request: CreateSandboxRequest,
    sandbox_id: str,
    namespace: str,
    *,
    fastpath_resource_pool: str = "default-pool",
    now: Optional[datetime] = None,
    expires_at_unix_seconds: Optional[int] = None,
    pool_resources: Optional[dict] = None,
    snapshot_limits: Optional[dict] = None,
    pool_is_resource_aware: bool = False,
    execd_access_token_verifier: Optional[str] = None,
) -> pb2.CreateSandboxRequest:
    """Map the accepted request subset to a FastPath v2 CreateSandboxRequest.

    Raises UnsupportedFieldError for any field the shared-Fastlet model cannot
    honor. The caller supplies the OpenSandbox sandbox_id, which becomes the
    idempotency key (request_id) and the Sandbox CRD name.

    Idempotency: FastPath treats expiry as part of the persisted initial
    intent, so a transport retry of the same sandbox_id must reuse the first
    absolute expiry. Callers can pass the previously normalized
    ``expires_at_unix_seconds``; when omitted it is derived from ``now``.

    Pool compatibility: ``pool_resources`` is the selected SandboxPool profile
    (e.g. {"cpu": "500m", "memory": "512Mi", "pids": "256"}). When provided,
    request ``resource_limits`` must match the pool for every key the pool
    defines and must not declare keys the pool does not define.

    Snapshot restores: ``snapshot_limits`` carries the recorded source
    limits; caller ``resource_limits`` must match them (not the pool), and a
    ResourceAware pool replays them as per-sandbox ``resources.limits``.
    """
    _reject_unsupported_fields(request)

    if request._resolved_rootfs_only and pool_is_resource_aware:
        if pool_resources is not None and request.resource_limits is not None and "pids" in request.resource_limits.root:
            pids = request.resource_limits.root["pids"]
            if "pids" not in pool_resources or not _quantities_equal(pids, pool_resources["pids"]):
                raise UnsupportedFieldError("resourceLimits", "pids must match the pool profile")
    elif snapshot_limits is not None:
        _validate_restore_limits(request, snapshot_limits, pool_resources)
    elif pool_resources is not None:
        _validate_resource_limits(request, pool_resources)

    image = request.image
    if image is None or not image.uri.strip():
        # A fast-sandbox SandboxPool defines Infra Components and resources,
        # not the workload image, so fsb rejects image-less requests even
        # when extensions.poolRef is set.
        raise UnsupportedFieldError("image", "a non-empty image.uri is required on fsb")

    if image.auth is not None:
        raise UnsupportedFieldError(
            "image.auth", "private-registry credentials are not carried to fast-sandbox"
        )

    if request.timeout is None:
        raise UnsupportedFieldError("timeout", ERROR_TIMEOUT_REQUIRED)

    if request.entrypoint is None:
        raise UnsupportedFieldError("entrypoint", "entrypoint is required when image is provided")

    if expires_at_unix_seconds is not None:
        expires_at = expires_at_unix_seconds
    else:
        now = now or datetime.now(timezone.utc)
        expires_at = int(now.timestamp()) + request.timeout

    create = pb2.CreateSandboxRequest(
        request_id=sandbox_id,
        namespace=namespace,
        image=image.uri,
        command=list(request.entrypoint),
        expires_at_unix_seconds=expires_at,
        completion=pb2.CREATE_COMPLETION_READY,
    )

    if request.env and not request.snapshot_id:
        for key, value in request.env.items():
            if value is None:
                raise UnsupportedFieldError(
                    "env",
                    f"null value for environment variable {key!r} is not supported "
                    "(FastPath v2 uses map<string,string>)",
                )
            create.envs[key] = value

    if request.metadata:
        create.metadata.update(request.metadata)

    # Every fsb sandbox registers an egress subject at create: the binding
    # is what makes the Fastlet run SET_BINDING (deny-first install, network
    # attachment) — the handler-relay surfaces (/policy/{uid},
    # /vault/{uid}) and the pause/resume state transfer attach to it. A
    # sandbox created without a networkPolicy seeds a no-op default-allow
    # record (the registration is the point — the sandbox behaves exactly
    # like today's policy-less one), and runtime changes ride the relay.
    if request.network_policy is not None:
        create.action_bindings.add(
            handler="egress", input=json.dumps(normalized_policy(request.network_policy))
        )
    else:
        create.action_bindings.add(
            handler="egress",
            input=json.dumps(DEFAULT_ALLOW_POLICY),
        )

    create.pool_ref = resolve_pool_ref(request, fastpath_resource_pool)

    # fast-sandbox persists metadata as labels (metadata.sandbox.fast.io/<key>)
    # and validates every entry; reject incompatible keys/values here so users
    # get a clear error instead of a confusing gRPC rejection.
    _validate_metadata(create.metadata)

    if not request._resolved_rootfs_only and snapshot_limits is not None and pool_is_resource_aware:
        _set_resource_limits(create, snapshot_limits, "snapshotLimits")

    if request.snapshot_id:
        if request._resolved_snapshot_runtime_envs is None:
            raise UnsupportedFieldError(
                "snapshotId",
                "snapshot lacks captured runtime env; capture a new snapshot before using runtime initialization",
            )
        if request._resolved_snapshot_execd_auth_enabled and not execd_access_token_verifier:
            raise UnsupportedFieldError("snapshotId", "authenticated snapshot requires a new execd token")
        envs = {**request._resolved_snapshot_runtime_envs, **(request.env or {})}
        create.action_bindings.add(
            handler="runtime-init",
            input=_runtime_init_input(
                sandbox_id, envs, execd_access_token_verifier, preserve_runtime_state=True,
            ),
        )

    return create


def map_template_create_request(
    request: CreateSandboxRequest,
    *,
    sandbox_id: str,
    namespace: str,
    image_ref: str,
    entrypoint: list[str],
    fastpath_resource_pool: str = "default-pool",
    now: Optional[datetime] = None,
    expires_at_unix_seconds: Optional[int] = None,
    template_machine: Optional[dict] = None,
    pool_is_resource_aware: bool = False,
    execd_access_token_verifier: Optional[str] = None,
) -> pb2.CreateSandboxRequest:
    """Map a template-mode CreateSandboxRequest to FastPath v2.

    The request validator already rejected the workload-shape fields and
    required ``timeout``; here the resolved template image reference
    becomes the FastPath ``image`` and the template's recorded entrypoint
    becomes the guest command. Idempotency and metadata rules match
    :func:`map_create_request`.

    OSEP-0026: on a ResourceAware pool the recorded effective machine shape
    (``template_machine``) is forwarded verbatim as per-sandbox
    ``resources.limits``; any other pool mode leaves the field unset.
    """
    _reject_unsupported_fields(request)
    if request.timeout is None:
        raise UnsupportedFieldError("timeout", ERROR_TIMEOUT_REQUIRED)

    if expires_at_unix_seconds is not None:
        expires_at = expires_at_unix_seconds
    else:
        now = now or datetime.now(timezone.utc)
        expires_at = int(now.timestamp()) + request.timeout

    create = pb2.CreateSandboxRequest(
        request_id=sandbox_id,
        namespace=namespace,
        image=image_ref,
        command=list(entrypoint),
        expires_at_unix_seconds=expires_at,
        completion=pb2.CREATE_COMPLETION_READY,
    )

    if request.metadata:
        create.metadata.update(request.metadata)

    # Same registration rule as map_create_request: every fsb sandbox gets
    # an egress subject at create.
    if request.network_policy is not None:
        create.action_bindings.add(
            handler="egress", input=json.dumps(normalized_policy(request.network_policy))
        )
    else:
        create.action_bindings.add(
            handler="egress", input=json.dumps(DEFAULT_ALLOW_POLICY),
        )

    create.pool_ref = resolve_pool_ref(request, fastpath_resource_pool)

    _validate_metadata(create.metadata)

    if pool_is_resource_aware:
        _set_resource_limits(create, template_machine, "templateMachine")

    create.action_bindings.add(
        handler="runtime-init",
        input=_runtime_init_input(sandbox_id, request.env or {}, execd_access_token_verifier),
    )

    return create


def _runtime_init_input(
    sandbox_id: str,
    env: dict[str, Optional[str]],
    execd_access_token_verifier: Optional[str] = None,
    *,
    preserve_runtime_state: bool = False,
) -> str:
    for key, value in env.items():
        try:
            key_bytes = key.encode("utf-8")
        except UnicodeEncodeError as exc:
            raise UnsupportedFieldError("env", "environment variable keys must be valid UTF-8") from exc
        if not key_bytes or len(key_bytes) > 256:
            raise UnsupportedFieldError("env", "environment variable keys must contain 1 to 256 UTF-8 bytes")
        if key.upper() in RUNTIME_INIT_RESERVED_ENVS:
            raise UnsupportedFieldError("env", f"environment variable {key!r} is reserved by execd")
        if value is None:
            raise UnsupportedFieldError("env", f"null value for environment variable {key!r} is not supported")
        if "\x00" in key or "\x00" in value:
            raise UnsupportedFieldError("env", "environment variable keys and values must not contain NUL")

    # A new sandbox identity starts at generation 1; retries reuse the same input.
    init_input = {
        "sandboxId": sandbox_id,
        "generation": 1,
        "entrypointPolicy": "keep",
        "preserveRuntimeState": preserve_runtime_state,
        "envs": env,
    }
    if execd_access_token_verifier:
        init_input["accessTokenHash"] = "sha256:" + execd_access_token_verifier.rsplit(":", 1)[-1]
        init_input["accessTokenVerifier"] = execd_access_token_verifier
    payload = json.dumps(init_input)
    if len(payload.encode("utf-8")) > MAX_RUNTIME_INIT_INPUT_BYTES:
        raise UnsupportedFieldError("env", "runtime-init binding input must not exceed 64 KiB")
    return payload


def _set_resource_limits(
    create: pb2.CreateSandboxRequest, machine: Optional[dict], field: str
) -> None:
    """Fail-fast validation + verbatim forwarding; FastPath stays
    authoritative for budget checks."""
    cpu = str((machine or {}).get("cpu") or "")
    memory = str((machine or {}).get("memory") or "")
    try:
        cpu_quantity = _canonical_quantity(cpu)
        memory_quantity = _canonical_quantity(memory)
    except Exception:
        raise UnsupportedFieldError(
            field,
            f"recorded shape is not a valid quantity pair: cpu={cpu!r}, memory={memory!r}",
        ) from None
    if cpu_quantity <= 0 or memory_quantity <= 0:
        raise UnsupportedFieldError(
            field,
            f"recorded shape must be positive: cpu={cpu!r}, memory={memory!r}",
        )
    if cpu_quantity < decimal.Decimal("0.01"):
        raise UnsupportedFieldError(
            field,
            f"recorded cpu {cpu!r} is below the FastPath minimum of 10m",
        )
    create.resources.limits.cpu = cpu
    create.resources.limits.memory = memory


def _validate_restore_limits(
    request: CreateSandboxRequest, recorded: dict, pool_resources: Optional[dict]
) -> None:
    """Snapshot restores fix cpu/memory to the recorded source shape; any
    other key (pids) stays pool-owned and is validated against the pool
    profile exactly as a plain create would be."""
    if request.resource_limits is None:
        return
    limits = request.resource_limits.root
    for key, value in limits.items():
        if key in recorded:
            baseline, source = recorded[key], "the snapshot's recorded"
        elif pool_resources is not None and key in pool_resources:
            baseline, source = pool_resources[key], "the SandboxPool profile"
        else:
            raise UnsupportedFieldError(
                "resourceLimits",
                f"{key!r} is not part of the snapshot's recorded shape; "
                "resources are fixed by the source sandbox",
            )
        if not _quantities_equal(baseline, value):
            raise UnsupportedFieldError(
                "resourceLimits",
                f"{key!r}={value!r} does not match {source} {key!r}={baseline!r}; "
                "resources are fixed per restore source",
            )


def _validate_resource_limits(request: CreateSandboxRequest, pool_resources: dict) -> None:
    if request.resource_limits is None:
        return
    limits = request.resource_limits.root
    for key, value in limits.items():
        if key not in pool_resources:
            raise UnsupportedFieldError(
                "resourceLimits",
                f"{key!r} is not defined by the selected SandboxPool; "
                "resources are fixed by SandboxPool.spec.sandboxResources",
            )
        if not _quantities_equal(pool_resources[key], value):
            raise UnsupportedFieldError(
                "resourceLimits",
                f"{key!r}={value!r} does not match the SandboxPool profile "
                f"{key!r}={pool_resources[key]!r}; resources are fixed per pool",
            )


# m is handled separately.
_DECIMAL_QUANTITY_SUFFIXES = {"k": 3, "M": 6, "G": 9, "T": 12, "P": 15, "E": 18}
_BINARY_QUANTITY_SUFFIXES = {"Ki": 10, "Mi": 20, "Gi": 30, "Ti": 40, "Pi": 50, "Ei": 60}

_DNS_LABEL_PATTERN = r"^[a-z0-9]([-a-z0-9]*[a-z0-9])?$"
_LABEL_VALUE_PATTERN = r"^[A-Za-z0-9]([-_.A-Za-z0-9]*[A-Za-z0-9])?$"
_MAX_LABEL_LENGTH = 63


def _validate_metadata(metadata: dict) -> None:
    """Reject metadata entries fast-sandbox cannot persist as labels."""
    for key, value in metadata.items():
        if len(key) > _MAX_LABEL_LENGTH or not re.fullmatch(_DNS_LABEL_PATTERN, key):
            raise UnsupportedFieldError(
                "metadata",
                f"metadata key {key!r} must be a DNS label (lowercase alphanumeric "
                "and hyphens, max 63 chars): fast-sandbox persists metadata as labels",
            )
        if len(value) > _MAX_LABEL_LENGTH or not re.fullmatch(_LABEL_VALUE_PATTERN, value):
            raise UnsupportedFieldError(
                "metadata",
                f"metadata value for {key!r} must be a Kubernetes label value "
                "(alphanumeric, '-', '_', '.', max 63 chars)",
            )


def _quantities_equal(a: str, b: str) -> bool:
    """Compare Kubernetes resource quantities canonically ("0.5" == "500m", "1Gi" == "1024Mi")."""
    try:
        return _canonical_quantity(a) == _canonical_quantity(b)
    except Exception:
        # Fall back to the raw comparison for unparseable values so the
        # rejection message stays accurate.
        return a == b


def _canonical_quantity(value: str) -> decimal.Decimal:
    # Covers the Kubernetes quantity grammar (see config's
    # _KUBERNETES_QUANTITY_RE), including the sub-integer n/u suffixes.
    value = value.strip()
    if value.endswith("n"):
        return decimal.Decimal(value[:-1]) / 10**9
    if value.endswith("u"):
        return decimal.Decimal(value[:-1]) / 10**6
    if value.endswith("m"):
        return decimal.Decimal(value[:-1]) / 1000
    for suffix, exponent in _BINARY_QUANTITY_SUFFIXES.items():
        if value.endswith(suffix):
            return decimal.Decimal(value[: -len(suffix)]) * (decimal.Decimal(2) ** exponent)
    for suffix, exponent in _DECIMAL_QUANTITY_SUFFIXES.items():
        if value.endswith(suffix):
            return decimal.Decimal(value[: -len(suffix)]) * (decimal.Decimal(10) ** exponent)
    return decimal.Decimal(value)


def _reject_unsupported_fields(request: CreateSandboxRequest) -> None:
    """Reject pod-identity-dependent fields that have no shared-Fastlet meaning."""
    if request.lifecycle is not None:
        if request.lifecycle.has_hooks:
            raise UnsupportedFieldError(
                "lifecycle",
                "lifecycle hooks are not supported by the fsb backend; "
                "only lifecycle.idlePolicy is accepted (OSEP-0024)",
            )
        if request.lifecycle.renewal_policy is not None:
            raise UnsupportedFieldError(
                "lifecycle.renewalPolicy",
                "renew-on-access is not supported by the fsb backend; fsb rejects "
                "the deprecated extensions['access.renew.extend.seconds'] key too "
                "(OSEP-0009)",
            )
        # idlePolicy is validated and persisted as a CR annotation by the service.
    # snapshotId is allowed: restore resolution replaced it with the snapshot
    # artifact reference (restore_config.image) before routing reached fsb.
    if request.platform is not None:
        raise UnsupportedFieldError("platform", "scheduling is per Fastlet pool, not per sandbox")
    if request.resource_requests is not None:
        raise UnsupportedFieldError(
            "resourceRequests",
            "resources are fixed by SandboxPool.spec.sandboxResources",
        )
    # credentialProxy is accepted and ignored at create time (OSEP-0022):
    # the vault is not carried at create — it is set after creation through
    # the server vault API over the FastPath handler relay.
    if request.volumes:
        raise UnsupportedFieldError(
            "volumes", "Fastlet child containers cannot receive dynamic mounts"
        )
    if request.secure_access:
        raise UnsupportedFieldError(
            "secureAccess",
            "secure access on fsb is deferred to phase 1b; not supported in phase 1a",
        )
    for key in request.extensions or {}:
        if key not in SUPPORTED_EXTENSION_KEYS:
            raise UnsupportedFieldError(
                f"extensions[{key!r}]",
                "extension keys are rejected unless explicitly supported by fsb",
            )
