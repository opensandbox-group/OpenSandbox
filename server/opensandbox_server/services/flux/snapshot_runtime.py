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

# Copyright 2026 Alibaba Group Holding Ltd.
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

"""Flux-sandbox snapshot runtime.

Delegates snapshot create/delete to the flux-sandbox controller's gRPC
``SandboxProviderService``. Uses a synchronous gRPC channel because the
``PersistedSnapshotService`` invokes snapshot operations in a
``ThreadPoolExecutor`` (sync context), not in the asyncio event loop.
"""

from __future__ import annotations

import logging
from typing import Optional

import grpc

from opensandbox_server.services.flux import (
    fluxsandbox_pb2,
    fluxsandbox_pb2_grpc,
    snapshot_service_pb2,
    snapshot_service_pb2_grpc,
)
from opensandbox_server.services.snapshot_models import SnapshotState
from opensandbox_server.services.snapshot_runtime import SnapshotRuntimeStatus

logger = logging.getLogger(__name__)

VM_SNAPSHOT_UNSUPPORTED_ERROR_CODE = "CAPABILITY_NOT_SUPPORTED"

# The flux-sandbox CreateSandboxSnapshot response uses lowercase state values
# ("ready", "failed"); SnapshotState uses capitalized values ("Ready", "Failed").
# Map them so the server-side state machine comparisons work correctly.
_STATE_MAP = {
    "ready": SnapshotState.READY,
    "failed": SnapshotState.FAILED,
    "creating": SnapshotState.CREATING,
}

_TRANSIENT_LOOKUP_CODES = {
    grpc.StatusCode.ABORTED,
    grpc.StatusCode.DEADLINE_EXCEEDED,
    grpc.StatusCode.RESOURCE_EXHAUSTED,
    grpc.StatusCode.UNAVAILABLE,
}


def _map_state(value: str) -> SnapshotState:
    if not value:
        return SnapshotState.FAILED
    return _STATE_MAP.get(value.lower(), SnapshotState.FAILED)


class FluxSnapshotRuntime:
    """SnapshotRuntime that delegates to flux-sandbox gRPC."""

    def __init__(
        self,
        endpoint: str,
        auth_token: Optional[str] = None,
        timeout_seconds: float = 15.0,
        use_tls: bool = False,
    ) -> None:
        if use_tls:
            self._channel = grpc.secure_channel(endpoint, grpc.ssl_channel_credentials())
        else:
            self._channel = grpc.insecure_channel(endpoint)
        self._stub = fluxsandbox_pb2_grpc.SandboxProviderServiceStub(self._channel)
        self._snapshot_stub = snapshot_service_pb2_grpc.SnapshotServiceStub(self._channel)
        self._timeout = timeout_seconds
        self._metadata = (("authorization", f"Bearer {auth_token}"),) if auth_token else ()

    def supports_create_snapshot(self) -> bool:
        return True

    def create_snapshot_unsupported_message(self) -> str:
        return "Snapshot management is not implemented for this runtime."

    def create_snapshot(
        self,
        snapshot_id: str,
        sandbox_id: str,
        spec: Optional[SnapshotCreateSpec] = None,
    ) -> Optional[SnapshotRuntimeStatus]:
        if spec is not None and spec.snapshot_type is SnapshotType.VM_SNAPSHOT:
            # The flux-sandbox provider only creates Rootfs image snapshots;
            # VM checkpoints are a Kata/Firecracker-K8s capability.
            return SnapshotRuntimeStatus(
                state=SnapshotState.FAILED,
                reason=VM_SNAPSHOT_UNSUPPORTED_ERROR_CODE,
                message="VM snapshots are not supported by the Flux runtime.",
                error_code=VM_SNAPSHOT_UNSUPPORTED_ERROR_CODE,
            )
        try:
            resp = self._stub.CreateSandboxSnapshot(
                fluxsandbox_pb2.CreateSandboxSnapshotRequest(  # type: ignore[attr-defined]
                    sandbox_id=sandbox_id,
                    snapshot_id=snapshot_id,
                ),
                timeout=self._timeout,
                metadata=self._metadata,
            )
        except grpc.RpcError as e:
            raise RuntimeError(f"CreateSandboxSnapshot gRPC failed: {e.details()}") from e
        return SnapshotRuntimeStatus(
            state=_map_state(resp.state),
            image=resp.image or None,
            team_id=resp.team_id or None,
            reason=resp.reason or None,
            message=resp.message or None,
        )

    def get_snapshot_status(self, snapshot_id: str) -> Optional[SnapshotRuntimeStatus]:
        return self.inspect_snapshot(snapshot_id)

    def delete_snapshot(self, snapshot_id: str, image: Optional[str] = None, team_id: Optional[str] = None) -> None:
        try:
            self._stub.DeleteSandboxSnapshot(
                fluxsandbox_pb2.DeleteSandboxSnapshotRequest(  # type: ignore[attr-defined]
                    image=image or "",
                    team_id=team_id or "",
                    snapshot_id=snapshot_id,
                ),
                timeout=self._timeout,
                metadata=self._metadata,
            )
        except grpc.RpcError as e:
            if (
                not image
                and e.code() == grpc.StatusCode.INVALID_ARGUMENT
                and "image is required" in (e.details() or "")
            ):
                # Older SandboxSched versions have no metadata-only delete and
                # also never persist failed rows. Preserve their no-op behavior.
                logger.info("Deleting snapshot %s without an image on a legacy Flux backend", snapshot_id)
                return
            raise RuntimeError(f"DeleteSandboxSnapshot gRPC failed: {e.details()}") from e

    def inspect_snapshot(self, snapshot_id: str, image: Optional[str] = None) -> SnapshotRuntimeStatus:
        """Inspect the scheduler-owned result before trusting a local image.

        The local image is only a fallback for a backend that predates
        SnapshotService or no longer knows this UUID. A CREATING or FAILED
        backend verdict must win, otherwise migrated rows with an image would
        be reported READY forever without any scheduler confirmation.
        """
        try:
            resp = self._snapshot_stub.GetSnapshot(
                snapshot_service_pb2.GetSnapshotRequest(snapshot_id=snapshot_id),  # type: ignore[attr-defined]
                timeout=self._timeout,
                metadata=self._metadata,
            )
        except grpc.RpcError as e:
            # Older SandboxSched versions do not expose SnapshotService, and a
            # transient lookup error cannot prove that no backend result exists.
            # A local image is durable evidence that the artifact was created;
            # otherwise keep the row pending and let the HA service apply its
            # normal stale timeout instead of replaying creation.
            logger.warning("Unable to inspect Flux snapshot %s: %s", snapshot_id, e.details())
            if image:
                return self._ready_from_local_image(image, e.details())
            reason = (
                "snapshot_recovery_lookup_unavailable"
                if e.code() in _TRANSIENT_LOOKUP_CODES
                else "snapshot_recovery_lookup_failed"
            )
            return SnapshotRuntimeStatus(
                state=SnapshotState.CREATING,
                reason=reason,
                message=e.details() or "Snapshot lookup failed.",
            )

        if not resp.found or resp.snapshot is None:
            if image:
                # Legacy/migrated row: the scheduler has no row to confirm, but
                # the local image handle proves the artifact exists.
                return self._ready_from_local_image(image, "SandboxSched has no snapshot row.")
            return SnapshotRuntimeStatus(
                state=SnapshotState.CREATING,
                reason="snapshot_recovery_not_found",
                message="SandboxSched has not published a snapshot result yet.",
            )

        snapshot = resp.snapshot
        return SnapshotRuntimeStatus(
            state=_map_state(snapshot.state),
            image=snapshot.image or None,
            team_id=snapshot.team_id or None,
            reason=snapshot.reason or None,
            message=snapshot.message or None,
        )

    @staticmethod
    def _ready_from_local_image(image: str, detail: str) -> SnapshotRuntimeStatus:
        return SnapshotRuntimeStatus(
            state=SnapshotState.READY,
            image=image,
            reason="snapshot_recovery_ready",
            message=f"Snapshot image exists locally; {detail}",
        )


__all__ = ["FluxSnapshotRuntime"]
