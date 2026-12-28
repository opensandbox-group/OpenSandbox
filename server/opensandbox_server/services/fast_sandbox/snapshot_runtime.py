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

"""Fast-sandbox snapshot runtime (Path B: submit intent, converge via watch).

``create_snapshot`` submits ``CreateSandboxSnapshot`` over FastPath and returns
a non-terminal status immediately; terminal state is observed by the status
watch on the fast-sandbox ``SandboxSnapshot`` CRs and by callers re-reading
``inspect_snapshot`` (which resolves authoritative status over FastPath).
"""

from __future__ import annotations

# pyright: reportAttributeAccessIssue=false
# protobuf-generated modules expose dynamic attributes.

import json
import logging
from dataclasses import replace
from threading import Lock
import time
from typing import Callable, Iterable, Optional
from uuid import UUID

from fastapi import HTTPException, status

from opensandbox_server.services.constants import EXECD_ACCESS_TOKEN_ENV
from opensandbox_server.services.fast_sandbox.create_mapping import (
    RUNTIME_INIT_RESERVED_ENVS,
    SOURCE_SNAPSHOT_ANNOTATION,
)
from opensandbox_server.services.fast_sandbox.fastpath_client import (
    FastPathClient,
    FastPathError,
    FastPathFailedPrecondition,
    FastPathInvalidArgument,
    FastPathNotFound,
    namespaced_reference,
)
from opensandbox_server.services.fast_sandbox.generated import fastpath_pb2 as pb2
from opensandbox_server.services.k8s.snapshot_runtime import (
    PUBLIC_SNAPSHOT_NAME_PREFIX,
    build_public_snapshot_name,
)
from opensandbox_server.services.snapshot_models import (
    SnapshotCreateSource,
    SnapshotRecord,
    SnapshotRestoreConfig,
    SnapshotState,
)
from opensandbox_server.services.snapshot_runtime import (
    SNAPSHOT_CREATE_CONFLICT_REASON,
    SNAPSHOT_CREATE_SOURCE_UID_MISMATCH_REASON,
    SNAPSHOT_MODE_FULL,
    SNAPSHOT_MODE_ROOTFS_ONLY,
    SNAPSHOT_PUBLISHING_REASON,
    SnapshotRuntimePreflightError,
    SnapshotRuntimeStatus,
    normalize_snapshot_mode,
)

GROUP = "sandbox.fast.io"
VERSION = "v1alpha2"
PLURAL = "sandboxsnapshots"
SANDBOX_PLURAL = "sandboxes"

# fast-sandbox OCI artifacts (templates, snapshots, checkpoints) carry this
# prefix; restore/create image references that start with it take the OCI
# publication path upstream.
OCI_IMAGE_PREFIX = "oci://"

# FastPath validates snapshot metadata keys as DNS-1123 labels and projects
# them onto CR labels as "metadata.sandbox.fast.io/<key>" (same convention as
# sandbox metadata).
SNAPSHOT_ID_METADATA_KEY = "opensandbox-snapshot-id"
SNAPSHOT_ID_LABEL_KEY = f"metadata.sandbox.fast.io/{SNAPSHOT_ID_METADATA_KEY}"
_SNAPSHOT_ID_LABEL = SNAPSHOT_ID_LABEL_KEY

logger = logging.getLogger(__name__)

_PUBLISHING_PHASES = frozenset({"SNAPSHOT_PHASE_PUBLISHING", "PUBLISHING"})
_TERMINAL_READY_PHASES = frozenset({"SNAPSHOT_PHASE_SUCCEEDED", "SUCCEEDED"})
_TERMINAL_FAILED_PHASES = frozenset({"SNAPSHOT_PHASE_FAILED", "FAILED"})
_BACKEND_FSB = "fsb"
# Hardcoded 24h post-terminal CR safety TTL (with delete_manifest_on_ttl=False)
# so etcd never accumulates orphaned SandboxSnapshot CRs if active retirement is missed.
SNAPSHOT_CR_TTL_SECONDS_AFTER_FINISHED = 24 * 60 * 60
_MANIFEST_IN_USE_PREFIX = "snapshot manifest is in use"
_RETAIN_ARTIFACT_CACHE_SECONDS = 30.0


def snapshot_id_from_crd(obj: dict) -> Optional[str]:
    """Reverse-map a SandboxSnapshot CR to the server snapshot id.

    The id is carried in the ``metadata.sandbox.fast.io/opensandbox-snapshot-id``
    label set at create time; the deterministic CR name
    (``osb-snap-<uuid hex>``) is the fallback.
    """
    metadata = obj.get("metadata") if isinstance(obj, dict) else None
    if not isinstance(metadata, dict):
        return None
    labels = metadata.get("labels") or {}
    snapshot_id = labels.get(_SNAPSHOT_ID_LABEL)
    if snapshot_id:
        return str(snapshot_id)
    name = metadata.get("name") or ""
    if name.startswith(PUBLIC_SNAPSHOT_NAME_PREFIX):
        try:
            return str(UUID(hex=name[len(PUBLIC_SNAPSHOT_NAME_PREFIX) :]))
        except ValueError:
            return None
    return None


class FastSandboxSnapshotRuntime:
    """Non-blocking fsb snapshot runtime backed by FastPath v2."""

    def __init__(
        self,
        fastpath_client: FastPathClient,
        k8s_client,
        *,
        namespace: str,
        lookup_snapshot: Callable[[str], SnapshotRecord | None] | None = None,
    ) -> None:
        self._fastpath = fastpath_client
        self._k8s_client = k8s_client
        self._namespace = namespace
        self._lookup_snapshot = lookup_snapshot
        self._watched_namespaces: set[str] = set()
        self._watch_lock = Lock()
        self._on_change: Optional[Callable[[str, str], None]] = None
        self._retain_artifact_lock = Lock()
        self._peer_supports_retain_artifact: Optional[bool] = None
        self._retain_artifact_reprobe_at: float = 0.0

    def supports_create_snapshot(self) -> bool:
        return True

    def supports_synchronous_create(self) -> bool:
        return True

    def create_snapshot_unsupported_message(self) -> str:
        return ""

    def preflight_create_snapshot(
        self,
        sandbox_id: str,
        *,
        namespace: str | None = None,
        mode: str | None = None,
    ) -> None:
        # Mode compatibility (native vs OCI artifact paths) is gated
        # authoritatively by fast-sandbox; reject Full snapshots on sandboxes
        # with attached volumes here so callers get an immediate 409.
        normalized_mode = normalize_snapshot_mode(mode)
        ns = namespace if namespace is not None else self._namespace
        try:
            resp = self._fastpath.get_sandbox(ns, sandbox_id)
        except FastPathNotFound as exc:
            raise SnapshotRuntimePreflightError(
                f"Cannot snapshot sandbox {sandbox_id}: the fsb sandbox was not found."
            ) from exc
        except FastPathError as exc:
            raise SnapshotRuntimePreflightError(
                f"Cannot verify snapshot runtime for sandbox {sandbox_id}."
            ) from exc
        if normalized_mode != SNAPSHOT_MODE_ROOTFS_ONLY:
            sandbox = getattr(resp, "sandbox", None)
            if getattr(sandbox, "volumes", None):
                raise SnapshotRuntimePreflightError(
                    f"Cannot create Full snapshot for sandbox {sandbox_id}: "
                    "sandboxes with attached volumes only support RootfsOnly snapshots."
                )

    def create_snapshot(
        self,
        snapshot_id: str,
        sandbox_id: str,
        *,
        namespace: str | None = None,
        mode: str | None = None,
        create_source: SnapshotCreateSource | None = None,
    ) -> SnapshotRuntimeStatus:
        snapshot_name = build_public_snapshot_name(snapshot_id)
        ns = namespace if namespace is not None else self._namespace
        self._ensure_namespace_watch(ns)

        mode = normalize_snapshot_mode(mode)
        resource_limits = None
        pool_ref = None
        runtime_envs: dict[str, str] | None = None
        execd_auth_enabled = False
        if create_source is None:
            source_cr = self._source_sandbox_cr(ns, sandbox_id)
            source_spec = source_cr.get("spec")
            if not isinstance(source_spec, dict):
                source_spec = {}
            source_image = source_spec.get("image")
            if not source_image:
                # The encoding decides template_name semantics; guessing wrong is
                # a guaranteed upstream rejection.
                return SnapshotRuntimeStatus(
                    state=SnapshotState.FAILED,
                    reason="snapshot_runtime_create_failed",
                    message=(
                        f"Cannot snapshot sandbox {sandbox_id}: its Sandbox CR "
                        "image or runtime-init configuration could not be read "
                        "to determine the artifact encoding (native vs OCI)."
                    ),
                )
            metadata = source_cr.get("metadata")
            if not isinstance(metadata, dict):
                metadata = {}
            uid = metadata.get("uid")
            if not isinstance(uid, str) or not uid.strip():
                return SnapshotRuntimeStatus(
                    state=SnapshotState.FAILED,
                    reason="snapshot_runtime_create_failed",
                    message=f"Cannot snapshot sandbox {sandbox_id}: its Sandbox CR UID could not be read.",
                )
            create_source = SnapshotCreateSource(uid=uid, image=str(source_image))
            raw_pool_ref = source_spec.get("poolRef")
            if isinstance(raw_pool_ref, str) and raw_pool_ref.strip():
                pool_ref = raw_pool_ref.strip()
            if "resources" in source_spec:
                resources = source_spec["resources"]
                limits = resources.get("limits") if isinstance(resources, dict) else None
                cpu = limits.get("cpu") if isinstance(limits, dict) else None
                memory = limits.get("memory") if isinstance(limits, dict) else None
                # For Full snapshots, only an omitted resources field confirms pool defaults.
                if mode is None and not all(
                    type(limit) in (str, int) and str(limit).strip() for limit in (cpu, memory)
                ):
                    return SnapshotRuntimeStatus(
                        state=SnapshotState.FAILED,
                        reason="snapshot_runtime_create_failed",
                        message=(
                            f"Cannot snapshot sandbox {sandbox_id}: its Sandbox CR "
                            "resources must include both CPU and memory limits."
                        ),
                    )
                if mode is None or (cpu and memory):
                    resource_limits = {"cpu": str(cpu), "memory": str(memory)}
            annotations = metadata.get("annotations") or {}
            source_id = (
                annotations.get(SOURCE_SNAPSHOT_ANNOTATION)
                if mode != SNAPSHOT_MODE_ROOTFS_ONLY else None
            )
            runtime_config = self._parse_source_runtime_init(source_spec, source_id, ns)
            if runtime_config is None:
                return SnapshotRuntimeStatus(
                    state=SnapshotState.FAILED,
                    reason="snapshot_runtime_create_failed",
                    message=(
                        f"Cannot snapshot sandbox {sandbox_id}: its Sandbox CR "
                        "runtime-init configuration or source snapshot is missing or invalid."
                    ),
                )
            runtime_envs, execd_auth_enabled = runtime_config
        else:
            # Replay the same request even if the source CR has disappeared or changed.
            source_image = create_source.image

        expected_uid = create_source.uid if create_source is not None else ""
        request = pb2.CreateSandboxSnapshotRequest(
            request_id=snapshot_name,
            sandbox=namespaced_reference(ns, sandbox_id, expected_uid=expected_uid),
            ttl_seconds_after_finished=SNAPSHOT_CR_TTL_SECONDS_AFTER_FINISHED,
            delete_manifest_on_ttl=False,
        )
        if mode == SNAPSHOT_MODE_ROOTFS_ONLY:
            request.mode = pb2.SNAPSHOT_MODE_ROOTFS_ONLY
        if not str(source_image).startswith(OCI_IMAGE_PREFIX):
            # native publishes under a template-name index key; OCI snapshots
            # omit it and restore from the returned manifest_ref.
            request.template_name = snapshot_name
        request.metadata[SNAPSHOT_ID_METADATA_KEY] = snapshot_id
        response = None
        try:
            response = self._fastpath.create_sandbox_snapshot(request)
        except FastPathNotFound as exc:
            return SnapshotRuntimeStatus(
                state=SnapshotState.FAILED,
                reason="snapshot_runtime_create_failed",
                message=f"Failed to create fsb snapshot {snapshot_name}: source sandbox not found: {exc}",
            )
        except FastPathError as exc:
            if (
                expected_uid
                and exc.code == "ABORTED"
                and exc.message.startswith(f"Sandbox UID changed: expected {expected_uid}, current ")
            ):
                # This detail comes from FastPath's reference check before the
                # intent write. Errors from the Fastlet carry its error code prefix.
                return SnapshotRuntimeStatus(
                    state=SnapshotState.FAILED,
                    reason=SNAPSHOT_CREATE_SOURCE_UID_MISMATCH_REASON,
                    message=f"Failed to create fsb snapshot {snapshot_name}: {exc}",
                )
            if exc.code == "FAILED_PRECONDITION":
                # Re-entry fence: the sandbox is already held by another
                # snapshot's dump window. Conflict semantics, not a failure.
                return SnapshotRuntimeStatus(
                    state=SnapshotState.FAILED,
                    reason=SNAPSHOT_CREATE_CONFLICT_REASON,
                    message=f"Failed to create fsb snapshot {snapshot_name}: {exc}",
                )
            # The request is durable and idempotent by request_id, so it may
            # have been persisted before the error (e.g. a lost reply). Unless
            # FastPath confirms it is absent, report it as submitted whatever
            # its phase: a failed status would leave it without a record, and
            # convergence records its terminal state, or its absence, once the
            # row exists.
            try:
                self._fastpath.get_sandbox_snapshot(ns, snapshot_name)
            except FastPathNotFound:
                return SnapshotRuntimeStatus(
                    state=SnapshotState.FAILED,
                    reason="snapshot_runtime_create_failed",
                    message=f"Failed to create fsb snapshot {snapshot_name}: {exc}",
                )
            except FastPathError as probe_exc:
                logger.warning(
                    f"Could not check fsb snapshot {snapshot_name} after a failed create "
                    f"({exc}): {probe_exc}"
                )
        if response is not None and getattr(response, "snapshot", None) is not None:
            observed = self._status_from_info(response.snapshot)
            if observed.state == SnapshotState.READY:
                limits, limits_ok = resource_limits, True
                if mode == SNAPSHOT_MODE_ROOTFS_ONLY:
                    limits, limits_ok = self._try_source_sandbox_limits(
                        ns, sandbox_id, expected_uid=expected_uid
                    )
                    if not limits_ok:
                        limits = resource_limits
                if limits_ok or limits is not None:
                    # Keep observed.mode un-defaulted so snapshot_mode_unconfirmed still triggers.
                    return replace(
                        observed,
                        resource_limits=limits,
                        create_source=create_source,
                        pool_ref=pool_ref,
                        runtime_envs=runtime_envs,
                        execd_auth_enabled=execd_auth_enabled,
                    )
            if observed.state == SnapshotState.FAILED:
                try:
                    self.delete_snapshot(snapshot_id, namespace=ns)
                    return observed
                except Exception as cleanup_exc:  # noqa: BLE001 - persist row if cleanup fails
                    logger.warning(
                        f"Could not clean up failed fsb snapshot {snapshot_name}; "
                        f"persisting row for recovery: {cleanup_exc}"
                    )

        if mode == SNAPSHOT_MODE_ROOTFS_ONLY:
            resource_limits = (
                self._source_sandbox_limits(ns, sandbox_id, expected_uid=expected_uid)
                or resource_limits
            )
        return SnapshotRuntimeStatus(
            state=SnapshotState.CREATING,
            reason="snapshot_runtime_submitted",
            message=(
                f"fsb snapshot {snapshot_name} accepted in namespace {ns}; "
                "completion is observed via watch."
            ),
            backend=_BACKEND_FSB,
            resource_limits=resource_limits,
            mode=mode,
            create_source=create_source,
            pool_ref=pool_ref,
            runtime_envs=runtime_envs,
            execd_auth_enabled=execd_auth_enabled,
        )

    def _try_source_sandbox_limits(
        self,
        namespace: str,
        sandbox_id: str,
        *,
        expected_uid: str = "",
    ) -> tuple[Optional[dict], bool]:
        try:
            info = self._fastpath.get_sandbox(
                namespace, sandbox_id, expected_uid=expected_uid
            ).sandbox
            requirements = getattr(info, "resources", None)
            limits = getattr(requirements, "limits", None) if requirements is not None else None
            if limits is None or not (limits.cpu and limits.memory):
                return None, True
            return {"cpu": limits.cpu, "memory": limits.memory}, True
        except FastPathError as exc:
            logger.warning(
                f"Could not read resource limits of sandbox {namespace}/{sandbox_id} "
                f"for snapshot replay: {exc}"
            )
            return None, False

    def _source_sandbox_limits(
        self,
        namespace: str,
        sandbox_id: str,
        *,
        expected_uid: str = "",
    ) -> Optional[dict]:
        return self._try_source_sandbox_limits(
            namespace, sandbox_id, expected_uid=expected_uid
        )[0]

    def _source_sandbox_cr(self, namespace: str, sandbox_id: str) -> dict:
        try:
            cr = self._k8s_client.get_custom_object(
                group=GROUP,
                version=VERSION,
                namespace=namespace,
                plural=SANDBOX_PLURAL,
                name=sandbox_id,
            )
        except Exception:  # noqa: BLE001 - never log source payloads from API errors
            logger.warning(
                f"Failed to read Sandbox CR {namespace}/{sandbox_id} before snapshot"
            )
            return {}
        return cr if isinstance(cr, dict) else {}

    def _parse_source_runtime_init(
        self, spec: dict, source_id: str | None, namespace: str,
    ) -> tuple[dict[str, str] | None, bool] | None:
        """Capture immutable runtime-init and execd-auth state from a source Sandbox CR spec."""
        raw_spec_envs = spec.get("envs", [])
        if not isinstance(raw_spec_envs, list):
            return None
        runtime_envs: dict[str, str] = {}
        execd_auth_enabled = False
        # Only inspect spec.envs for EXECD_ACCESS_TOKEN auth state; startup-only
        # envs (e.g. EXECD_ENVS) must not be replayed into runtime-init inputs.
        for item in raw_spec_envs:
            if not isinstance(item, dict):
                return None
            name = item.get("name")
            if not isinstance(name, str) or not name:
                return None
            if name.strip().upper() != EXECD_ACCESS_TOKEN_ENV:
                continue
            if item.get("valueFrom") is not None:
                return None
            value = item.get("value", "")
            if not isinstance(value, str):
                return None
            if value:
                execd_auth_enabled = True

        bindings = spec.get("actionBindings", [])
        if not isinstance(bindings, list):
            return None
        found_runtime_init = False
        for binding in bindings:
            if not isinstance(binding, dict) or not isinstance(binding.get("handler"), str):
                return None
            if binding["handler"] != "runtime-init":
                continue
            if found_runtime_init:
                return None
            found_runtime_init = True
            raw_input = binding.get("input")
            if not isinstance(raw_input, str):
                return None
            try:
                payload = json.loads(raw_input)
            except ValueError:
                return None
            if not isinstance(payload, dict):
                return None
            envs = payload.get("envs", {})
            if not isinstance(envs, dict) or any(
                not isinstance(key, str) or not isinstance(value, str)
                for key, value in envs.items()
            ):
                return None
            for key, value in envs.items():
                if key.strip().upper() == EXECD_ACCESS_TOKEN_ENV:
                    if value:
                        execd_auth_enabled = True
                    continue
                if key.strip().upper() not in RUNTIME_INIT_RESERVED_ENVS:
                    runtime_envs[key] = value
            # Presence is authoritative even without local signing-key configuration.
            if "accessTokenHash" in payload or "accessTokenVerifier" in payload:
                execd_auth_enabled = True
        # A Full restore without runtime-init keeps execd memory. A new binding,
        # even an explicitly empty one, supersedes that inherited state.
        if not found_runtime_init and source_id is not None:
            source = self._lookup_snapshot(source_id) if self._lookup_snapshot else None
            if (
                source is None
                or source.status.state != SnapshotState.READY
                or source.mode == SNAPSHOT_MODE_ROOTFS_ONLY
                or source.restore_config.backend != "fsb"
                # Only single-tenant restores can use unscoped records.
                # Tenant restores already require an exact namespace match.
                or source.namespace not in (None, namespace)
            ):
                return None
            execd_auth_enabled = execd_auth_enabled or source.restore_config.execd_auth_enabled
            inherited = source.restore_config.runtime_envs
            if inherited is None:
                # Legacy records can still be captured, but cannot safely rebind env.
                return None, execd_auth_enabled
            runtime_envs = {
                key: value for key, value in inherited.items()
                if key.strip().upper() not in RUNTIME_INIT_RESERVED_ENVS
            }
        return runtime_envs, execd_auth_enabled

    def get_snapshot_status(self, snapshot_id: str) -> SnapshotRuntimeStatus:
        return self.inspect_snapshot(snapshot_id)

    def retire_snapshot_cr(
        self,
        snapshot_id: str,
        *,
        namespace: str | None = None,
        source_sandbox_id: str | None = None,
        restore_config: Optional[SnapshotRestoreConfig] = None,
        mode: str | None = None,
    ) -> None:
        """Best-effort CR-only cleanup after terminal Succeeded metadata is persisted."""
        del source_sandbox_id
        if not self._can_retire_snapshot_cr(restore_config, mode=mode):
            return
        snapshot_name = build_public_snapshot_name(snapshot_id)
        ns = namespace if namespace is not None else self._namespace
        if not self._supports_retain_artifact(ns):
            return
        self._delete_snapshot_cr_retaining_artifact(ns, snapshot_name)

    def _supports_retain_artifact(self, namespace: str) -> bool:
        """Verify the FastPath peer implements #461 before sending retain_artifact=True.

        An older FastPath peer silently ignores proto3 field 2 (retain_artifact)
        on DeleteSandboxSnapshotRequest and deletes the remote OCI manifests.
        Probing DeleteSnapshotManifest with empty fields performs zero side
        effects: >= #461 rejects with INVALID_ARGUMENT during input validation,
        whereas < #461 rejects unknown RPCs with UNIMPLEMENTED.
        """
        now = time.monotonic()
        with self._retain_artifact_lock:
            if (
                self._peer_supports_retain_artifact is not None
                and now < self._retain_artifact_reprobe_at
            ):
                return self._peer_supports_retain_artifact
        try:
            self._fastpath.delete_snapshot_manifest(
                namespace,
                pool_ref="",
                manifest_ref="",
                snapshot_id="",
            )
        except FastPathInvalidArgument:
            with self._retain_artifact_lock:
                self._peer_supports_retain_artifact = True
                self._retain_artifact_reprobe_at = (
                    time.monotonic() + _RETAIN_ARTIFACT_CACHE_SECONDS
                )
            return True
        except FastPathError as exc:
            if exc.code == "UNIMPLEMENTED":
                with self._retain_artifact_lock:
                    self._peer_supports_retain_artifact = False
                    self._retain_artifact_reprobe_at = (
                        time.monotonic() + _RETAIN_ARTIFACT_CACHE_SECONDS
                    )
                logger.info(
                    "FastPath peer does not support DeleteSnapshotManifest yet; "
                    "skipping early SandboxSnapshot CR retirement."
                )
                return False
            logger.warning(
                f"Could not verify FastPath retain_artifact support in {namespace}: {exc}"
            )
            return False
        return False

    @staticmethod
    def _can_retire_snapshot_cr(
        restore_config: Optional[SnapshotRestoreConfig],
        *,
        mode: str | None = None,
    ) -> bool:
        if restore_config is None:
            return False
        if normalize_snapshot_mode(mode) == SNAPSHOT_MODE_ROOTFS_ONLY and not (
            (restore_config.manifest_ref or "").strip()
            and (restore_config.artifact_digest or "").strip()
        ):
            return False
        manifest_ref = (restore_config.manifest_ref or restore_config.image or "").strip()
        if manifest_ref.startswith(OCI_IMAGE_PREFIX):
            return bool(
                (restore_config.pool_ref or "").strip()
                and (restore_config.fsb_snapshot_id or "").strip()
            )
        return bool((restore_config.image or "").strip())

    def _delete_snapshot_cr_retaining_artifact(
        self, namespace: str, snapshot_name: str
    ) -> None:
        try:
            self._fastpath.delete_sandbox_snapshot(
                namespace, snapshot_name, retain_artifact=True
            )
        except FastPathNotFound:
            return
        except FastPathError as exc:
            logger.warning(
                f"Best-effort CR retirement for fsb snapshot {namespace}/{snapshot_name} "
                f"failed (24h CR TTL remains active): {exc}"
            )

    def delete_snapshot(
        self,
        snapshot_id: str,
        image: Optional[str] = None,
        *,
        namespace: str | None = None,
        source_sandbox_id: str | None = None,
        restore_config: Optional[SnapshotRestoreConfig] = None,
    ) -> None:
        del source_sandbox_id
        snapshot_name = build_public_snapshot_name(snapshot_id)
        ns = namespace if namespace is not None else self._namespace
        manifest_ref = (
            (restore_config.manifest_ref if restore_config is not None else None)
            or image
            or ""
        ).strip()
        pool_ref = (
            (restore_config.pool_ref if restore_config is not None else None) or ""
        ).strip()
        fsb_snapshot_id = (
            (restore_config.fsb_snapshot_id if restore_config is not None else None) or ""
        ).strip()
        artifact_digest = (
            (restore_config.artifact_digest if restore_config is not None else None) or ""
        ).strip()

        if manifest_ref.startswith(OCI_IMAGE_PREFIX) and pool_ref and fsb_snapshot_id:
            try:
                self._fastpath.delete_snapshot_manifest(
                    ns,
                    pool_ref=pool_ref,
                    manifest_ref=manifest_ref,
                    snapshot_id=fsb_snapshot_id,
                    artifact_digest=artifact_digest,
                )
            except FastPathFailedPrecondition as exc:
                if exc.message.startswith(_MANIFEST_IN_USE_PREFIX):
                    raise HTTPException(
                        status_code=status.HTTP_409_CONFLICT,
                        detail={
                            "code": "SNAPSHOT::DELETE_CONFLICT",
                            "message": "snapshot image cannot be deleted due to a conflict",
                        },
                    ) from exc
                raise RuntimeError(
                    f"Failed to delete fsb snapshot manifest {manifest_ref}: {exc}"
                ) from exc
            except FastPathError as exc:
                if exc.code == "UNIMPLEMENTED":
                    with self._retain_artifact_lock:
                        self._peer_supports_retain_artifact = False
                        self._retain_artifact_reprobe_at = (
                            time.monotonic() + _RETAIN_ARTIFACT_CACHE_SECONDS
                        )
                else:
                    raise RuntimeError(
                        f"Failed to delete fsb snapshot manifest {manifest_ref}: {exc}"
                    ) from exc
            else:
                with self._retain_artifact_lock:
                    self._peer_supports_retain_artifact = True
                    self._retain_artifact_reprobe_at = (
                        time.monotonic() + _RETAIN_ARTIFACT_CACHE_SECONDS
                    )
                self._delete_snapshot_cr_retaining_artifact(ns, snapshot_name)
                return

        try:
            self._fastpath.delete_sandbox_snapshot(ns, snapshot_name)
        except FastPathNotFound:
            logger.info(f"fsb snapshot {snapshot_name} already absent")
            return
        except FastPathError as exc:
            raise RuntimeError(f"Failed to delete fsb snapshot {snapshot_name}: {exc}") from exc

    def inspect_snapshot(
        self,
        snapshot_id: str,
        image: Optional[str] = None,
        *,
        namespace: str | None = None,
        source_sandbox_id: str | None = None,
    ) -> SnapshotRuntimeStatus:
        snapshot_name = build_public_snapshot_name(snapshot_id)
        ns = namespace if namespace is not None else self._namespace
        try:
            response = self._fastpath.get_sandbox_snapshot(ns, snapshot_name)
        except FastPathNotFound:
            return SnapshotRuntimeStatus(
                state=SnapshotState.FAILED,
                reason="snapshot_recovery_missing_snapshot",
                message=f"fsb snapshot {snapshot_name} was not found in namespace {ns}.",
            )
        except FastPathError as exc:
            logger.warning(f"Failed to inspect fsb snapshot {snapshot_name}: {exc}")
            return SnapshotRuntimeStatus(
                state=SnapshotState.CREATING,
                reason="snapshot_runtime_inspect_failed",
                message=f"Failed to inspect fsb snapshot {snapshot_name}: {exc}",
            )

        status = self._status_from_info(response.snapshot)
        if status.state == SnapshotState.READY and source_sandbox_id:
            # Fill missing limits for RootfsOnly and Full snapshots that were
            # already creating before limits were captured from the source CR.
            status = replace(
                status,
                resource_limits=self._source_sandbox_limits(ns, source_sandbox_id),
            )
        return status

    # -- status watch ------------------------------------------------------

    def start_status_watch(
        self,
        on_change: Callable[[str, str], None],
        namespaces: Iterable[str] = (),
    ) -> None:
        """React to SandboxSnapshot CR changes with ``on_change(snapshot_id, namespace)``.

        One LIST/WATCH informer per namespace that owns snapshot work; every
        watch event and reconciling LIST item invokes the callback. Callbacks
        run on informer threads and must be cheap and thread-safe.
        """
        with self._watch_lock:
            self._on_change = on_change
        for namespace in sorted({*(ns for ns in namespaces if ns), self._namespace}):
            self._ensure_namespace_watch(namespace)

    def _ensure_namespace_watch(self, namespace: str) -> None:
        with self._watch_lock:
            if namespace in self._watched_namespaces or self._on_change is None:
                return
        watch_custom_objects = getattr(self._k8s_client, "watch_custom_objects", None)
        if watch_custom_objects is None:
            return
        try:
            informer = watch_custom_objects(
                GROUP, VERSION, namespace, PLURAL, self._on_crd_event
            )
        except Exception as exc:  # noqa: BLE001 - the watch must never break creating
            logger.warning(
                f"fsb snapshot status watch for {namespace}/{PLURAL} failed to start: {exc}"
            )
            return
        if informer is None:
            logger.debug(
                f"fsb snapshot watch failed to start; fsb snapshot {namespace}/{PLURAL} converges via reads only"
            )
            return
        with self._watch_lock:
            self._watched_namespaces.add(namespace)

    def _on_crd_event(self, event_type: str, obj: dict) -> None:
        snapshot_id = snapshot_id_from_crd(obj)
        if not snapshot_id:
            return
        with self._watch_lock:
            callback = self._on_change
        if callback is None:
            return
        metadata = (obj or {}).get("metadata") or {}
        namespace = metadata.get("namespace") or self._namespace
        try:
            callback(snapshot_id, namespace)
        except Exception as exc:  # noqa: BLE001 - never propagate into the watch
            logger.warning(
                f"fsb snapshot status callback failed for {namespace}/{snapshot_id}: {exc}"
            )

    def close(self) -> None:
        """Stop informer threads and close FastPath gRPC channels owned by the runtime."""
        stop_informers = getattr(self._k8s_client, "stop_informers", None)
        if stop_informers is not None:
            stop_informers()
        close_fastpath = getattr(self._fastpath, "close", None)
        if callable(close_fastpath):
            close_fastpath()

    # -- status mapping ------------------------------------------------------

    @staticmethod
    def _extract_restore_image(info) -> Optional[tuple[str, bool]]:
        template_name = (getattr(info, "template_name", "") or "").strip()
        if template_name:
            return template_name, False
        manifest_ref = (getattr(info, "manifest_ref", "") or "").strip()
        if manifest_ref.startswith(OCI_IMAGE_PREFIX):
            return manifest_ref, True
        return None

    @staticmethod
    def _status_from_info(info) -> SnapshotRuntimeStatus:
        phase = getattr(info, "phase", None)
        phase_name = pb2_phase_name(phase)
        message = (getattr(info, "message", "") or "").strip() or None
        mode = fsb_snapshot_mode(info)
        restore_image = FastSandboxSnapshotRuntime._extract_restore_image(info)
        manifest_ref = (getattr(info, "manifest_ref", "") or "").strip() or None
        artifact_digest = (getattr(info, "artifact_digest", "") or "").strip() or None
        fsb_snapshot_id = (getattr(info, "snapshot_id", "") or "").strip() or None

        if phase_name in _TERMINAL_READY_PHASES:
            if restore_image is not None:
                image, is_oci = restore_image
                return SnapshotRuntimeStatus(
                    state=SnapshotState.READY,
                    image=image,
                    reason="snapshot_runtime_ready",
                    message=(
                        "fsb snapshot OCI artifacts published successfully."
                        if is_oci
                        else "fsb snapshot artifacts published successfully."
                    ),
                    backend=_BACKEND_FSB,
                    mode=mode,
                    manifest_ref=manifest_ref,
                    artifact_digest=artifact_digest,
                    fsb_snapshot_id=fsb_snapshot_id,
                )
            return SnapshotRuntimeStatus(
                state=SnapshotState.FAILED,
                reason="snapshot_runtime_missing_image",
                message=(
                    "fsb snapshot succeeded without a template name or an "
                    "OCI manifest_ref; no runnable restore image."
                ),
                backend=_BACKEND_FSB,
                mode=mode,
            )

        if phase_name in _PUBLISHING_PHASES and bool(getattr(info, "local_consumable", False)):
            if restore_image is not None:
                image, _ = restore_image
                return SnapshotRuntimeStatus(
                    state=SnapshotState.READY,
                    image=image,
                    reason=SNAPSHOT_PUBLISHING_REASON,
                    message=(
                        message
                        or "fsb snapshot is locally consumable while remote publication continues."
                    ),
                    backend=_BACKEND_FSB,
                    mode=mode,
                    manifest_ref=manifest_ref,
                    artifact_digest=artifact_digest,
                    fsb_snapshot_id=fsb_snapshot_id,
                )

        if phase_name in _TERMINAL_FAILED_PHASES:
            return SnapshotRuntimeStatus(
                state=SnapshotState.FAILED,
                reason="snapshot_runtime_failed",
                message=message or "fsb snapshot creation failed.",
                backend=_BACKEND_FSB,
                mode=mode,
            )

        return SnapshotRuntimeStatus(
            state=SnapshotState.CREATING,
            reason="snapshot_runtime_in_progress",
            message=message or f"fsb snapshot phase is {phase_name or 'Pending'}.",
            backend=_BACKEND_FSB,
            mode=mode,
        )


def fsb_snapshot_mode(info) -> Optional[str]:
    """Map SandboxSnapshotInfo.mode onto the public mode value.

    UNSPECIFIED covers legacy Full snapshots and a not-yet-admitted task;
    both fall back to the persisted request mode (None = full).
    """
    mode = getattr(info, "mode", None)
    if mode is None:
        return None
    try:
        name = mode.name  # proto enum instance
    except AttributeError:
        try:
            name = pb2.SnapshotMode.Name(int(mode))
        except (TypeError, ValueError):
            return None
    if name == "SNAPSHOT_MODE_ROOTFS_ONLY":
        return SNAPSHOT_MODE_ROOTFS_ONLY
    if name == "SNAPSHOT_MODE_FULL":
        return SNAPSHOT_MODE_FULL
    return None


def pb2_phase_name(phase) -> str:
    """Best-effort enum name for a SnapshotPhase value (proto enum or int)."""
    try:
        return phase.name  # proto enum instance
    except AttributeError:
        pass
    try:
        return pb2.SnapshotPhase.Name(int(phase))
    except (TypeError, ValueError):
        return ""


__all__ = [
    "FastSandboxSnapshotRuntime",
    "fsb_snapshot_mode",
    "snapshot_id_from_crd",
]
