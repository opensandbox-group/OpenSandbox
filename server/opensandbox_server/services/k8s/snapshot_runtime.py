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

"""
Kubernetes-backed public snapshot runtime.
"""

from __future__ import annotations

from hashlib import sha256
from dataclasses import replace
from datetime import datetime
import logging
import time
from typing import Optional
from uuid import UUID, uuid4

from kubernetes.client import ApiException
from urllib3.exceptions import HTTPError

from opensandbox_server.services.k8s.snapshot_source import UnsupportedSnapshotSource, inspect_snapshot_source

from opensandbox_server.services.snapshot_models import (
    SnapshotArtifact,
    SnapshotState,
    SnapshotType,
    SnapshotSubmission,
)
from opensandbox_server.services.snapshot_runtime import (
    SnapshotCreateSpec,
    SnapshotRuntimeStatus,
    SnapshotRuntimeIdentityConflict,
    SnapshotRuntimeUnavailable,
)

logger = logging.getLogger(__name__)

_GROUP = "sandbox.opensandbox.io"
_VERSION = "v1alpha1"
_PLURAL = "sandboxsnapshots"
_BATCHSANDBOX_PLURAL = "batchsandboxes"


PUBLIC_SNAPSHOT_NAME_PREFIX = "osb-snap-"
PUBLIC_SNAPSHOT_TAG_PREFIX = "snap-"
PUBLIC_SNAPSHOT_SCOPE_LABEL = "opensandbox.io/snapshot-scope"
PUBLIC_SNAPSHOT_ID_LABEL = "opensandbox.io/snapshot-id"
PUBLIC_SNAPSHOT_SOURCE_SANDBOX_ID_LABEL = "opensandbox.io/source-sandbox-id"
PUBLIC_SNAPSHOT_SCOPE_VALUE = "public"
PUBLIC_SNAPSHOT_TYPE_LABEL = "opensandbox.io/snapshot-type"
PUBLIC_SNAPSHOT_TYPE_VM_VALUE = "vm"
SUBMISSION_METADATA_UID_ANNOTATION = "sandbox.opensandbox.io/snapshot-record-uid"
SUBMISSION_TOKEN_ANNOTATION = "sandbox.opensandbox.io/snapshot-submission-token"
VM_SNAPSHOT_DEFAULT_ERROR_CODE = "CHECKPOINT_FAILED"
VM_SNAPSHOT_UNSUPPORTED_ERROR_CODE = "CAPABILITY_NOT_SUPPORTED"
MAIN_CONTAINER_NAME = "sandbox"
DEFAULT_WAIT_TIMEOUT_SECONDS = 15 * 60
DEFAULT_POLL_INTERVAL_SECONDS = 2.0
DEFAULT_DELETE_WAIT_TIMEOUT_SECONDS = 30.0


def _stable_hex(value: str) -> str:
    try:
        return UUID(value).hex
    except ValueError:
        return sha256(value.encode("utf-8")).hexdigest()[:32]


def build_public_snapshot_name(snapshot_id: str) -> str:
    return f"{PUBLIC_SNAPSHOT_NAME_PREFIX}{_stable_hex(snapshot_id)}"


def build_public_snapshot_tag(snapshot_id: str) -> str:
    return f"{PUBLIC_SNAPSHOT_TAG_PREFIX}{_stable_hex(snapshot_id)}"


class KubernetesSnapshotRuntime:
    """Non-blocking snapshot runtime: submit intent, converge via watch.

    ``create_snapshot`` persists the SandboxSnapshot CR and returns a
    non-terminal status immediately; terminal state is observed by the status
    watch (``start_status_watch``) and by callers re-reading ``inspect_snapshot``.
    """

    def __init__(
        self,
        k8s_client,
        *,
        namespace: str,
        wait_timeout_seconds: float = DEFAULT_WAIT_TIMEOUT_SECONDS,
        poll_interval_seconds: float = DEFAULT_POLL_INTERVAL_SECONDS,
        delete_wait_timeout_seconds: float = DEFAULT_DELETE_WAIT_TIMEOUT_SECONDS,
        enable_vm_snapshot: bool = False,
        vm_runtime_class_name: str | None = None,
        rootfs_runtime_class_name: str | None = None,
    ) -> None:
        self._k8s_client = k8s_client
        self._namespace = namespace
        self._wait_timeout_seconds = wait_timeout_seconds
        self._poll_interval_seconds = poll_interval_seconds
        self._delete_wait_timeout_seconds = delete_wait_timeout_seconds
        self._enable_vm_snapshot = enable_vm_snapshot
        self._vm_runtime_class_name = vm_runtime_class_name
        self._rootfs_runtime_class_name = rootfs_runtime_class_name

    def warm_snapshot(self, record, request):
        from opensandbox_server.services.k8s.snapshot_warm import KubernetesSnapshotWarm
        return KubernetesSnapshotWarm(self).post(record, request)

    def get_snapshot_warm(self, record):
        from opensandbox_server.services.k8s.snapshot_warm import KubernetesSnapshotWarm
        return KubernetesSnapshotWarm(self).get(record)

    def supports_create_snapshot(self) -> bool:
        return self._workload_provider_type == PROVIDER_TYPE_BATCHSANDBOX

    def supports_synchronous_create(self) -> bool:
        return True

    def create_snapshot_unsupported_message(self) -> str:
        if self.supports_create_snapshot():
            return ""
        return (
            "Kubernetes snapshots are only supported when workload_provider is "
            f"'{PROVIDER_TYPE_BATCHSANDBOX}' (configured: '{self._workload_provider_type}')."
        )

    def preflight_create_snapshot(
        self,
        sandbox_id: str,
        *,
        namespace: str | None = None,
        mode: str | None = None,
    ) -> None:
        if not self.supports_create_snapshot():
            raise SnapshotRuntimeUnsupportedError(
                self.create_snapshot_unsupported_message()
            )
        reject_rootfs_only_mode(
            "Kubernetes rootfs snapshot commits are full-only", mode
        )
        ns = namespace if namespace is not None else self._namespace
        try:
            workload = self._k8s_client.get_custom_object(
                group=_GROUP,
                version=_VERSION,
                namespace=ns,
                plural=_BATCHSANDBOX_PLURAL,
                name=sandbox_id,
            )
            if workload is None:
                raise SnapshotRuntimePreflightError(
                    f"Cannot verify snapshot runtime for sandbox {sandbox_id}: "
                    "BatchSandbox was not found."
                )

            runtime = source_pod_runtime(
                self._k8s_client,
                workload,
                sandbox_id=sandbox_id,
                namespace=ns,
            )
        except SnapshotRuntimePreflightError:
            raise
        except RuntimeClassLookupError as exc:
            raise SnapshotRuntimePreflightError(
                f"Cannot verify snapshot runtime for sandbox {sandbox_id}: {exc}"
            ) from exc
        except Exception as exc:  # noqa: BLE001
            raise SnapshotRuntimePreflightError(
                f"Cannot verify snapshot runtime for sandbox {sandbox_id}."
            ) from exc

        if runtime is not None and is_gvisor_handler(runtime.handler):
            raise SnapshotRuntimeUnsupportedError(
                f"gVisor RuntimeClass {runtime.runtime_class_name!r} "
                f"(handler {runtime.handler!r}) "
                "does not support the built-in rootfs snapshot committer."
            )

    def prepare_snapshot_submission(self, snapshot_id: str, *, deadline: datetime) -> SnapshotSubmission:
        return SnapshotSubmission(token=str(uuid4()), runtime_name=build_public_snapshot_name(snapshot_id),
                                  deadline=deadline)

    def create_snapshot(
        self,
        snapshot_id: str,
        sandbox_id: str,
        spec: Optional[SnapshotCreateSpec] = None,
    ) -> Optional[SnapshotRuntimeStatus]:
        effective_spec = spec or SnapshotCreateSpec()
        identity = effective_spec.submission_identity
        if identity is not None and (
            not identity.metadata_uid or not identity.token
            or identity.runtime_name != build_public_snapshot_name(snapshot_id)
        ):
            return SnapshotRuntimeStatus(
                state=SnapshotState.FAILED, reason="snapshot_runtime_conflict",
                error_code="RUNTIME_INCOMPATIBLE", message="Snapshot submission identity is invalid.",
            )
        if effective_spec.snapshot_type is SnapshotType.VM_SNAPSHOT and not self._enable_vm_snapshot:
            # OSEP-0015 Phase 1 gate: without the downstream checkpoint agent an
            # accepted VM snapshot can only end in the 15-minute committing
            # timeout. Reject synchronously with the stable capability code
            # (same semantics as the Docker/Flux runtimes) and submit no CR.
            return SnapshotRuntimeStatus(
                state=SnapshotState.FAILED,
                snapshot_type=effective_spec.snapshot_type,
                reason=VM_SNAPSHOT_UNSUPPORTED_ERROR_CODE,
                message=(
                    "VM snapshots are disabled on this server "
                    "(kubernetes.enable_vm_snapshot=false); the OSEP-0015 "
                    "checkpoint agent integration is not enabled."
                ),
                error_code=VM_SNAPSHOT_UNSUPPORTED_ERROR_CODE,
            )
        try:
            source_name, effective_spec = inspect_snapshot_source(
                self._k8s_client, self._namespace, sandbox_id, effective_spec,
                vm_runtime_class_name=self._vm_runtime_class_name,
                rootfs_runtime_class_name=self._rootfs_runtime_class_name,
            )
        except UnsupportedSnapshotSource as exc:
            return SnapshotRuntimeStatus(
                state=SnapshotState.FAILED, reason=VM_SNAPSHOT_UNSUPPORTED_ERROR_CODE,
                error_code=VM_SNAPSHOT_UNSUPPORTED_ERROR_CODE, message=str(exc),
            )
        except Exception as exc:  # noqa: BLE001
            logger.warning("Failed to inspect snapshot source %s: %s", sandbox_id, exc)
            return SnapshotRuntimeStatus(
                state=SnapshotState.FAILED, reason="snapshot_source_inspect_failed", message=str(exc),
            )

        # When snapshotType was omitted, source inspection resolves it from the
        # live Pod RuntimeClass. Apply the VM gate only after that classification;
        # otherwise an omitted VM request would be treated as Rootfs and either
        # rejected or committed through the wrong runtime path.
        if effective_spec.snapshot_type is SnapshotType.VM_SNAPSHOT and not self._enable_vm_snapshot:
            return SnapshotRuntimeStatus(
                state=SnapshotState.FAILED,
                snapshot_type=effective_spec.snapshot_type,
                reason=VM_SNAPSHOT_UNSUPPORTED_ERROR_CODE,
                message=(
                    "VM snapshots are disabled on this server "
                    "(kubernetes.enable_vm_snapshot=false); the OSEP-0015 "
                    "checkpoint agent integration is not enabled."
                ),
                error_code=VM_SNAPSHOT_UNSUPPORTED_ERROR_CODE,
            )
        snapshot_name = build_public_snapshot_name(snapshot_id)
        body = self._build_snapshot_body(
            snapshot_id,
            sandbox_id,
            snapshot_name,
            spec=effective_spec,
        )
        body["spec"]["sandboxName"] = source_name
        if identity is not None:
            body["metadata"]["annotations"] = {
                SUBMISSION_METADATA_UID_ANNOTATION: identity.metadata_uid,
                SUBMISSION_TOKEN_ANNOTATION: identity.token,
            }
        should_validate_existing_source = False

        if self._postgresql_ha_enabled:
            observed = self._observe_before_create(snapshot_name, namespace=ns)
            if isinstance(observed, SnapshotRuntimeStatus):
                return observed
            if observed is not None:
                conflict = self._validate_existing_source(
                    observed,
                    sandbox_id,
                    require_source=True,
                )
                if conflict is not None:
                    return conflict
                # The existing CR may already be terminal (peer recovery);
                # one read lets the caller converge now.
                return self.inspect_snapshot(snapshot_id, namespace=ns)

        try:
            created_snapshot = self._k8s_client.create_custom_object(
                group=_GROUP,
                version=_VERSION,
                namespace=ns,
                plural=_PLURAL,
                body=body,
            )
        except ApiException as exc:
            if exc.status != 409:
                if self._postgresql_ha_enabled and _is_retryable_api_error(exc):
                    return SnapshotRuntimeStatus(
                        state=SnapshotState.CREATING,
                        reason="snapshot_runtime_create_retryable",
                        message=(
                            f"Kubernetes SandboxSnapshot {snapshot_name} create will be retried: {exc}"
                        ),
                    )
                return SnapshotRuntimeStatus(
                    state=SnapshotState.FAILED,
                    reason="snapshot_runtime_create_failed",
                    message=f"Failed to create Kubernetes SandboxSnapshot {snapshot_name}: {exc}",
                )
            logger.info("Kubernetes SandboxSnapshot %s already exists; continuing", snapshot_name)
            created_snapshot = None
            should_validate_existing_source = True
        except Exception as exc:  # noqa: BLE001
            logger.exception(f"Failed to create Kubernetes SandboxSnapshot {snapshot_name}: {exc}")
            if self._postgresql_ha_enabled:
                return SnapshotRuntimeStatus(
                    state=SnapshotState.CREATING,
                    reason="snapshot_runtime_create_retryable",
                    message=(
                        f"Kubernetes SandboxSnapshot {snapshot_name} create will be retried: {exc}"
                    ),
                )
            return SnapshotRuntimeStatus(
                state=SnapshotState.FAILED,
                reason="snapshot_runtime_create_failed",
                message=f"Failed to create Kubernetes SandboxSnapshot {snapshot_name}: {exc}",
            )

        if should_validate_existing_source:
            try:
                current = self._get_snapshot_cr(snapshot_name, namespace=ns)
            except Exception as exc:  # noqa: BLE001
                logger.warning(
                    f"Failed to inspect existing Kubernetes SandboxSnapshot "
                    f"{snapshot_name} after create conflict: {exc}"
                )
                if self._postgresql_ha_enabled:
                    return SnapshotRuntimeStatus(
                        state=SnapshotState.CREATING,
                        reason="snapshot_runtime_inspect_failed",
                        message=(
                            f"Failed to inspect Kubernetes SandboxSnapshot {snapshot_name} "
                            f"after create conflict: {exc}"
                        ),
                    )
            else:
                conflict = self._validate_existing_source(current, source_name, spec=effective_spec)
                if conflict is not None:
                    return conflict
                # The conflicting CR may already be terminal (a peer create
                # that finished); one read lets the caller converge now.
                return self.inspect_snapshot(snapshot_id, namespace=ns)

        if effective_spec.snapshot_type is SnapshotType.VM_SNAPSHOT:
            # VM snapshots submit the CR and return immediately: checkpoint
            # upload of a GB-scale memory image must not block the request.
            # Terminal state is reconciled from the CR later (OSEP-0015 §5).
            observed = self.inspect_snapshot(snapshot_id)
            observed = replace(observed, snapshot_type=effective_spec.snapshot_type)
            metadata = (created_snapshot or {}).get("metadata") or {}
            if metadata.get("uid"):
                if observed.runtime_uid and observed.runtime_uid != metadata["uid"]:
                    observed = SnapshotRuntimeStatus(
                        state=SnapshotState.FAILED, reason="snapshot_runtime_conflict",
                        error_code="RUNTIME_INCOMPATIBLE", message="VM snapshot CR identity changed after creation.",
                    )
                observed = replace(observed, runtime_uid=metadata["uid"], runtime_generation=metadata.get("generation"))
            return observed

        return self._wait_for_terminal_snapshot(snapshot_id, snapshot_type=effective_spec.snapshot_type)

    def get_snapshot_status(self, snapshot_id: str) -> Optional[SnapshotRuntimeStatus]:
        with self._namespace_lock:
            ns = self._snapshot_namespaces.get(snapshot_id)
        return self.inspect_snapshot(snapshot_id, namespace=ns)

    def delete_snapshot(
        self, snapshot_id: str, image: Optional[str] = None, *, expected_uid: str | None = None,
    ) -> bool:
        return self._delete_snapshot(snapshot_id, expected_uid=expected_uid, wait=True)

    def delete_snapshot_pending(
        self, snapshot_id: str, image: Optional[str] = None, *, expected_uid: str | None = None,
    ) -> bool:
        """Request deletion without making background reconciliation wait."""
        return self._delete_snapshot(snapshot_id, expected_uid=expected_uid, wait=False)

    def _delete_snapshot(self, snapshot_id: str, *, expected_uid: str | None, wait: bool) -> bool:
        snapshot_name = build_public_snapshot_name(snapshot_id)
        fallback = namespace if namespace is not None else self._namespace
        with self._namespace_lock:
            ns = self._snapshot_namespaces.pop(snapshot_id, fallback)
        try:
            return self._delete_snapshot_cr(snapshot_name, expected_uid=expected_uid, wait=wait)
        except ApiException as exc:
            if exc.status == 404:
                return True
            if exc.status == 409:
                return False
            if not exc.status or exc.status == 429 or exc.status >= 500:
                raise SnapshotRuntimeUnavailable(
                    f"Kubernetes SandboxSnapshot {snapshot_name} delete unavailable (HTTP {exc.status})"
                ) from exc
            raise RuntimeError(f"Failed to delete Kubernetes SandboxSnapshot {snapshot_name}: {exc}") from exc
        except (HTTPError, OSError) as exc:
            raise SnapshotRuntimeUnavailable(
                f"Kubernetes SandboxSnapshot {snapshot_name} deletion request unavailable"
            ) from exc

    def _delete_snapshot_cr(self, snapshot_name: str, *, expected_uid: str | None, wait: bool) -> bool:
        current = self._get_snapshot_cr(snapshot_name)
        if current is None:
            return True
        preconditions = None
        is_vm = ((current.get("spec") or {}).get("policy") or {}).get("type") == SnapshotType.VM_SNAPSHOT.value
        metadata = current.get("metadata") or {}
        if is_vm or expected_uid is not None:
            if not expected_uid or metadata.get("uid") != expected_uid:
                raise SnapshotRuntimeIdentityConflict(
                    "VM snapshot CR identity changed or was never bound; refusing deletion."
                )
            if not metadata.get("resourceVersion"):
                raise SnapshotRuntimeIdentityConflict(
                    "VM snapshot CR identity lacks resourceVersion; refusing deletion."
                )
            preconditions = {"uid": expected_uid, "resourceVersion": metadata["resourceVersion"]}
        if not (is_vm and metadata.get("deletionTimestamp")):
            try:
                self._k8s_client.delete_custom_object(
                    group=_GROUP,
                    version=_VERSION,
                    namespace=self._namespace,
                    plural=_PLURAL,
                    name=snapshot_name,
                    **({"preconditions": preconditions} if preconditions else {}),
                )
            except ApiException as exc:
                if not (wait and is_vm and exc.status == 409):
                    raise
        # After a conflict, poll only if the same VM snapshot is already terminating.
        deadline = time.monotonic() + (self._delete_wait_timeout_seconds if wait and is_vm else 0)
        while True:
            current = self._get_snapshot_cr(snapshot_name)
            if current is None:
                return True
            if not (wait and is_vm):
                return False
            metadata = current.get("metadata") or {}
            if metadata.get("uid") != expected_uid or not metadata.get("deletionTimestamp"):
                return False
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                return False
            time.sleep(min(self._poll_interval_seconds, remaining))

    def inspect_snapshot(
        self,
        snapshot_id: str,
        image: Optional[str] = None,
        *,
        namespace: str | None = None,
        source_sandbox_id: str | None = None,
    ) -> SnapshotRuntimeStatus:
        snapshot_name = build_public_snapshot_name(snapshot_id)
        if namespace:
            ns: str | None = namespace
        else:
            with self._namespace_lock:
                ns = self._snapshot_namespaces.get(snapshot_id)
        try:
            snapshot = self._get_snapshot_cr(snapshot_name, namespace=ns)
        except Exception as exc:  # noqa: BLE001
            logger.warning(f"Failed to inspect Kubernetes SandboxSnapshot {snapshot_name}: {exc}")
            return SnapshotRuntimeStatus(
                state=SnapshotState.CREATING,
                reason="snapshot_runtime_inspect_failed",
                message=f"Failed to inspect Kubernetes SandboxSnapshot {snapshot_name}: {exc}",
            )

        if snapshot is None:
            result = SnapshotRuntimeStatus(
                state=(
                    SnapshotState.CREATING
                    if self._postgresql_ha_enabled
                    else SnapshotState.FAILED
                ),
                reason="snapshot_recovery_missing_snapshot",
                message=(
                    f"Kubernetes SandboxSnapshot {snapshot_name} was not found"
                    + (
                        " and will be created during PostgreSQL recovery."
                        if self._postgresql_ha_enabled
                        else "."
                    )
                ),
            )
            if result.state == SnapshotState.FAILED:
                with self._namespace_lock:
                    self._snapshot_namespaces.pop(snapshot_id, None)
            return result

        result = self._snapshot_status_from_cr(snapshot)
        if result.state in {SnapshotState.READY, SnapshotState.FAILED}:
            with self._namespace_lock:
                self._snapshot_namespaces.pop(snapshot_id, None)
        return result

    def inspect_snapshot_submission(
        self, snapshot_id: str, *, submission: SnapshotSubmission, metadata_uid: str,
        source_sandbox_id: str, snapshot_type: SnapshotType,
    ) -> SnapshotRuntimeStatus:
        if submission.runtime_name != build_public_snapshot_name(snapshot_id):
            return SnapshotRuntimeStatus(
                state=SnapshotState.FAILED, reason="snapshot_runtime_conflict",
                error_code="RUNTIME_INCOMPATIBLE", message="Snapshot submission name changed.",
            )
        try:
            snapshot = self._get_snapshot_cr(submission.runtime_name)
        except Exception:
            return SnapshotRuntimeStatus(state=SnapshotState.CREATING, reason="snapshot_runtime_inspect_failed")
        if snapshot is None:
            return SnapshotRuntimeStatus(state=SnapshotState.CREATING, reason="snapshot_submission_pending")
        metadata = snapshot.get("metadata") or {}
        annotations = metadata.get("annotations") or {}
        labels = metadata.get("labels") or {}
        policy = ((snapshot.get("spec") or {}).get("policy") or {}).get("type") or SnapshotType.ROOTFS.value
        if (
            annotations.get(SUBMISSION_METADATA_UID_ANNOTATION) != metadata_uid
            or annotations.get(SUBMISSION_TOKEN_ANNOTATION) != submission.token
            or labels.get(PUBLIC_SNAPSHOT_ID_LABEL) != snapshot_id
            or labels.get(PUBLIC_SNAPSHOT_SOURCE_SANDBOX_ID_LABEL) != source_sandbox_id
            or policy != snapshot_type.value
        ):
            return SnapshotRuntimeStatus(
                state=SnapshotState.FAILED, reason="snapshot_runtime_conflict",
                error_code="RUNTIME_INCOMPATIBLE", message="Runtime CR belongs to another snapshot submission.",
            )
        return self._snapshot_status_from_cr(snapshot)

    def _build_snapshot_body(
        self,
        snapshot_id: str,
        sandbox_id: str,
        snapshot_name: str,
        *,
        spec: Optional[SnapshotCreateSpec] = None,
    ) -> dict:
        effective_spec = spec or SnapshotCreateSpec()
        labels = {
            PUBLIC_SNAPSHOT_ID_LABEL: snapshot_id,
            PUBLIC_SNAPSHOT_SOURCE_SANDBOX_ID_LABEL: sandbox_id,
            PUBLIC_SNAPSHOT_SCOPE_LABEL: PUBLIC_SNAPSHOT_SCOPE_VALUE,
        }
        cr_spec: dict = {
            "sandboxName": sandbox_id,
        }

        if effective_spec.snapshot_type is SnapshotType.VM_SNAPSHOT:
            labels[PUBLIC_SNAPSHOT_TYPE_LABEL] = PUBLIC_SNAPSHOT_TYPE_VM_VALUE
            cr_spec["policy"] = {"type": SnapshotType.VM_SNAPSHOT.value}
            if effective_spec.runtime_class_name:
                cr_spec["runtimeClassName"] = effective_spec.runtime_class_name

        return {
            "apiVersion": f"{_GROUP}/{_VERSION}",
            "kind": "SandboxSnapshot",
            "metadata": {
                "name": snapshot_name,
                "namespace": self._namespace,
                "labels": labels,
            },
            "spec": cr_spec,
        }

    def _get_snapshot_cr(self, snapshot_name: str, *, namespace: str | None = None) -> Optional[dict]:
        return self._k8s_client.get_custom_object(
            group=_GROUP,
            version=_VERSION,
            namespace=namespace if namespace is not None else self._namespace,
            plural=_PLURAL,
            name=snapshot_name,
            fresh=True,
        )

    def _validate_existing_source(
        self,
        snapshot: Optional[dict],
        sandbox_id: str,
        *,
        spec: Optional[SnapshotCreateSpec] = None,
    ) -> Optional[SnapshotRuntimeStatus]:
        if snapshot is None:
            return None

        if not isinstance(snapshot, dict):
            return None

        existing_sandbox = snapshot.get("spec", {}).get("sandboxName")
        if existing_sandbox not in (None, sandbox_id):
            return SnapshotRuntimeStatus(
                state=SnapshotState.FAILED,
                reason="snapshot_runtime_conflict",
                message=(
                    "Kubernetes SandboxSnapshot already exists for a different "
                    f"source sandbox: {existing_sandbox}"
                ),
            )

        effective_spec = spec or SnapshotCreateSpec()
        if effective_spec.submission_identity is not None:
            annotations = (snapshot.get("metadata") or {}).get("annotations") or {}
            identity = effective_spec.submission_identity
            if (
                annotations.get(SUBMISSION_METADATA_UID_ANNOTATION) != identity.metadata_uid
                or annotations.get(SUBMISSION_TOKEN_ANNOTATION) != identity.token
            ):
                return SnapshotRuntimeStatus(
                    state=SnapshotState.FAILED, reason="snapshot_runtime_conflict",
                    error_code="RUNTIME_INCOMPATIBLE", message="Existing runtime CR has another submission identity.",
                )
        existing_policy_type = (snapshot.get("spec", {}).get("policy") or {}).get("type") or SnapshotType.ROOTFS.value
        if existing_policy_type != effective_spec.snapshot_type.value:
            return SnapshotRuntimeStatus(
                state=SnapshotState.FAILED,
                reason="snapshot_runtime_conflict",
                message=f"Kubernetes SandboxSnapshot already exists with a different snapshot policy: {existing_policy_type}",
            )
        if effective_spec.snapshot_type is SnapshotType.VM_SNAPSHOT and (
            existing_sandbox != sandbox_id
            or snapshot.get("spec", {}).get("runtimeClassName") != effective_spec.runtime_class_name
        ):
            return SnapshotRuntimeStatus(
                state=SnapshotState.FAILED, reason="snapshot_runtime_conflict",
                message="Existing VM snapshot source or runtime class does not match the accepted request.",
            )

        return None

    def _wait_for_terminal_snapshot(
        self, snapshot_id: str, *, snapshot_type: SnapshotType | None = None,
    ) -> SnapshotRuntimeStatus:
        deadline = time.monotonic() + self._wait_timeout_seconds
        while True:
            runtime_status = self.inspect_snapshot(snapshot_id)
            if runtime_status.state in (SnapshotState.READY, SnapshotState.FAILED):
                return replace(runtime_status, snapshot_type=snapshot_type or runtime_status.snapshot_type)

            if time.monotonic() >= deadline:
                return SnapshotRuntimeStatus(
                    state=SnapshotState.FAILED,
                    snapshot_type=snapshot_type,
                    reason="snapshot_runtime_timeout",
                    message=(
                        "Timed out waiting for Kubernetes SandboxSnapshot "
                        f"{build_public_snapshot_name(snapshot_id)} to complete."
                    ),
                )

            time.sleep(self._poll_interval_seconds)

    def _snapshot_status_from_cr(self, snapshot: dict) -> SnapshotRuntimeStatus:
        status = self._snapshot_status_without_submission(snapshot)
        metadata = snapshot.get("metadata") or {}
        annotations = metadata.get("annotations") or {}
        labels = metadata.get("labels") or {}
        return replace(
            status, runtime_uid=metadata.get("uid"), runtime_generation=metadata.get("generation"),
            source_sandbox_id=labels.get(PUBLIC_SNAPSHOT_SOURCE_SANDBOX_ID_LABEL) or status.source_sandbox_id,
            submission_metadata_uid=annotations.get(SUBMISSION_METADATA_UID_ANNOTATION),
            submission_token=annotations.get(SUBMISSION_TOKEN_ANNOTATION),
        )

    def _snapshot_status_without_submission(self, snapshot: dict) -> SnapshotRuntimeStatus:
        status = snapshot.get("status", {})
        phase = status.get("phase")
        policy_type = ((snapshot.get("spec") or {}).get("policy") or {}).get("type")

        if policy_type == SnapshotType.VM_SNAPSHOT.value:
            source_name = (snapshot.get("spec") or {}).get("sandboxName")
            public_source_id = ((snapshot.get("metadata") or {}).get("labels") or {}).get(
                PUBLIC_SNAPSHOT_SOURCE_SANDBOX_ID_LABEL,
            ) or source_name
            if public_source_id and source_name not in (public_source_id, f"sandbox-{public_source_id}"):
                return SnapshotRuntimeStatus(
                    state=SnapshotState.FAILED, reason="RUNTIME_INCOMPATIBLE", error_code="RUNTIME_INCOMPATIBLE",
                    message="VM snapshot public source ID and workload name disagree.",
                )
            deleting = bool((snapshot.get("metadata") or {}).get("deletionTimestamp"))
            if phase == "Succeed" and not deleting:
                metadata = snapshot.get("metadata") or {}
                generation = metadata.get("generation")
                if (
                    not metadata.get("uid")
                    or type(generation) is not int
                    or generation <= 0
                    or status.get("observedGeneration") != generation
                ):
                    return SnapshotRuntimeStatus(
                        state=SnapshotState.FAILED, reason="RUNTIME_INCOMPATIBLE", error_code="RUNTIME_INCOMPATIBLE",
                        message="VM snapshot CR identity or observed generation is invalid.",
                    )
            return replace(
                self._vm_snapshot_status_from_cr(status, phase, deleting=deleting),
                source_sandbox_id=public_source_id,
                runtime_uid=(snapshot.get("metadata") or {}).get("uid"),
                runtime_generation=(snapshot.get("metadata") or {}).get("generation"),
            )

        if phase == "Succeed":
            if status.get("format") == "qemu-v1":
                return SnapshotRuntimeStatus(
                    state=SnapshotState.FAILED,
                    reason="snapshot_restore_qemu_not_supported",
                    message=(
                        "QEMU VMState restore is currently supported only by "
                        "BatchSandbox pause/resume; the public snapshot API does "
                        "not yet persist the complete Pod template restore plan."
                    ),
                )
            image_status = self._select_restore_image(status.get("containers") or [])
            if image_status.state == SnapshotState.FAILED:
                return image_status
            return SnapshotRuntimeStatus(
                state=SnapshotState.READY,
                image=image_status.image,
                reason="snapshot_runtime_ready",
                message="Kubernetes snapshot image created successfully.",
            )

        if phase == "Failed":
            reason, message = self._failure_reason_and_message(status)
            return SnapshotRuntimeStatus(
                state=SnapshotState.FAILED,
                reason=reason,
                message=message,
            )

        return SnapshotRuntimeStatus(
            state=SnapshotState.CREATING,
            reason="snapshot_runtime_in_progress",
            message=f"Kubernetes SandboxSnapshot phase is {phase or 'Pending'}.",
        )

    def _vm_snapshot_status_from_cr(
        self,
        status: dict,
        phase: str,
        *,
        deleting: bool = False,
    ) -> SnapshotRuntimeStatus:
        if deleting:
            return SnapshotRuntimeStatus(
                state=SnapshotState.DELETING,
                reason="snapshot_runtime_deleting",
                message="Kubernetes SandboxSnapshot is being deleted.",
            )

        if phase == "Succeed":
            artifact_uri = status.get("artifactUri")
            if not artifact_uri:
                return SnapshotRuntimeStatus(
                    state=SnapshotState.FAILED,
                    reason="snapshot_runtime_missing_artifact",
                    message="Kubernetes SandboxSnapshot succeeded without an artifact URI.",
                )
            artifact = SnapshotArtifact(
                uri=artifact_uri,
                digest=status.get("archiveSha256"),
                size_bytes=status.get("artifactSizeBytes"),
            )
            fingerprint = status.get("runtimeFingerprint") or None
            return SnapshotRuntimeStatus(
                state=SnapshotState.READY,
                artifact=artifact,
                runtime_fingerprint=fingerprint,
                resources=status.get("resources") or None,
                runtime_class_name=(
                    fingerprint.get("runtimeClassName")
                    if isinstance(fingerprint, dict)
                    else None
                ),
                reason="snapshot_runtime_ready",
                message="Kubernetes snapshot artifact created successfully.",
            )

        if phase == "Failed":
            reason, message = self._failure_reason_and_message(status)
            error_code = self._vm_error_code(status, reason)
            if error_code != reason:
                # The CR classified the failure with a stable code; surface it
                # as the machine-readable reason too.
                reason = error_code
            return SnapshotRuntimeStatus(
                state=SnapshotState.FAILED,
                reason=reason,
                message=message,
                error_code=error_code,
            )

        return SnapshotRuntimeStatus(
            state=SnapshotState.CREATING,
            reason="snapshot_runtime_in_progress",
            message=f"Kubernetes SandboxSnapshot phase is {phase or 'Pending'}.",
        )

    @staticmethod
    def _vm_error_code(status: dict, reason: str) -> str:
        # OSEP-0015 §13 stable error codes are bare identifiers (e.g.
        # CHECKPOINT_TIMEOUT). Prefer the CR errorCode, fall back to the
        # condition reason, and map transport-level fallbacks to the stable
        # generic code when the CR reports neither.
        explicit = status.get("errorCode") or reason
        if not explicit or explicit == "snapshot_runtime_failed":
            return VM_SNAPSHOT_DEFAULT_ERROR_CODE
        return explicit

    def _select_restore_image(self, containers: list[dict]) -> SnapshotRuntimeStatus:
        if not containers:
            return SnapshotRuntimeStatus(
                state=SnapshotState.FAILED,
                reason="snapshot_runtime_missing_image",
                message="Kubernetes SandboxSnapshot succeeded without container image status.",
            )

        sandbox_containers = [
            container for container in containers
            if container.get("containerName") == MAIN_CONTAINER_NAME
        ]
        if sandbox_containers:
            image = sandbox_containers[0].get("imageUri")
            if image:
                return SnapshotRuntimeStatus(state=SnapshotState.READY, image=image)

        if len(containers) == 1 and containers[0].get("imageUri"):
            return SnapshotRuntimeStatus(
                state=SnapshotState.READY,
                image=containers[0]["imageUri"],
            )

        return SnapshotRuntimeStatus(
            state=SnapshotState.FAILED,
            reason="snapshot_restore_image_ambiguous",
            message="Kubernetes SandboxSnapshot did not identify a single restorable sandbox container image.",
        )

    @staticmethod
    def _failure_reason_and_message(status: dict) -> tuple[str, str]:
        for condition in status.get("conditions") or []:
            if condition.get("type") == "Failed" and condition.get("status") == "True":
                return (
                    condition.get("reason") or "snapshot_runtime_failed",
                    condition.get("message") or "Kubernetes snapshot creation failed.",
                )
        return (
            "snapshot_runtime_failed",
            "Kubernetes snapshot creation failed.",
        )

    def _observe_before_create(
        self,
        snapshot_name: str,
        *,
        namespace: str,
    ) -> Optional[dict] | SnapshotRuntimeStatus:
        try:
            return self._get_snapshot_cr(snapshot_name, namespace=namespace)
        except ApiException as exc:
            if not _is_retryable_api_error(exc):
                return SnapshotRuntimeStatus(
                    state=SnapshotState.FAILED,
                    reason="snapshot_runtime_inspect_failed",
                    message=(
                        f"Failed to observe Kubernetes SandboxSnapshot {snapshot_name} "
                        f"before create: {exc}"
                    ),
                )
            logger.warning(
                f"Failed to observe Kubernetes SandboxSnapshot {snapshot_name} "
                f"before create: {exc}"
            )
            return SnapshotRuntimeStatus(
                state=SnapshotState.CREATING,
                reason="snapshot_runtime_inspect_failed",
                message=(
                    f"Failed to observe Kubernetes SandboxSnapshot {snapshot_name} before create: {exc}"
                ),
            )
        except Exception as exc:  # noqa: BLE001
            logger.warning(
                f"Failed to observe Kubernetes SandboxSnapshot {snapshot_name} "
                f"before create: {exc}"
            )
            return SnapshotRuntimeStatus(
                state=SnapshotState.CREATING,
                reason="snapshot_runtime_inspect_failed",
                message=(
                    f"Failed to observe Kubernetes SandboxSnapshot {snapshot_name} before create: {exc}"
                ),
            )


__all__ = [
    "KubernetesSnapshotRuntime",
    "build_public_snapshot_name",
    "build_public_snapshot_tag",
]
