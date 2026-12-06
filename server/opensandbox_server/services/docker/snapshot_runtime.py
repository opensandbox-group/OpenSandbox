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
Docker-backed snapshot runtime.

``create_snapshot`` blocks on ``docker commit`` and returns the final status in
one call, so the snapshot service worker can persist terminal state from that
single result. ``supports_synchronous_create`` is False: the snapshot row is
persisted first and the commit runs in the service's background worker.
"""

from __future__ import annotations

import logging
import posixpath
from typing import Any, Optional

from docker.errors import APIError, DockerException, ImageNotFound, NotFound as DockerNotFound
from fastapi import HTTPException, status
from requests.exceptions import ConnectTimeout, ReadTimeout

from opensandbox_server.services.constants import (
    OPENSANDBOX_LIFECYCLE,
    SANDBOX_ID_LABEL,
    SandboxErrorCodes,
)
from opensandbox_server.services.snapshot_models import SnapshotState
from opensandbox_server.services.snapshot_runtime import (
    SnapshotRuntimePreflightError,
    SnapshotRuntimeStatus,
    SnapshotRuntimeUnsupportedError,
    reject_rootfs_only_mode,
)

logger = logging.getLogger(__name__)


SNAPSHOT_IMAGE_REPOSITORY = "opensandbox-snapshots"

# gVisor keeps rootfs writes in an internal filestore when its default
# ``--overlay2=root:self`` is active. ``docker commit`` then captures only
# that opaque file (``/.gvisor.filestore.*``), so snapshots look READY while
# restoring none of the sandbox's writes. Require ``--overlay2=none``.
_GVISOR_FILESTORE_PREFIX = "/.gvisor.filestore"


def _basename(path: str | None) -> str:
    if not path:
        return ""
    return path.rsplit("/", 1)[-1]


def _is_gvisor_runtime_path(path: str | None) -> bool:
    name = _basename(path)
    return name == "runsc" or name.startswith("runsc-")


def _runtime_args_list(runtime_cfg: dict | None) -> list[str]:
    if not isinstance(runtime_cfg, dict):
        return []
    for key in ("runtimeArgs", "args", "Args", "runtime_args"):
        raw = runtime_cfg.get(key)
        if isinstance(raw, list):
            return [str(item) for item in raw]
        if isinstance(raw, str) and raw.strip():
            return raw.split()
    return []


def _has_overlay2_none(runtime_args: list[str]) -> bool:
    """Return True when args explicitly disable gVisor's root:self overlay."""
    for index, arg in enumerate(runtime_args):
        if arg == "--overlay2=none" or arg.startswith("--overlay2=none,"):
            return True
        if arg == "--overlay2" and index + 1 < len(runtime_args):
            if runtime_args[index + 1] == "none" or runtime_args[index + 1].startswith("none,"):
                return True
    return False


def _diff_paths(diff_entries) -> list[str]:
    paths: list[str] = []
    for entry in diff_entries or []:
        if isinstance(entry, dict):
            path = entry.get("Path") or entry.get("path")
        else:
            path = entry
        if isinstance(path, str) and path:
            paths.append(path)
    return paths


def _is_gvisor_filestore_only_diff(diff_entries) -> bool:
    paths = _diff_paths(diff_entries)
    if not paths:
        return False
    return all(
        path == _GVISOR_FILESTORE_PREFIX
        or path.startswith(_GVISOR_FILESTORE_PREFIX + ".")
        or path.startswith(_GVISOR_FILESTORE_PREFIX + "/")
        for path in paths
    )


def build_snapshot_image_ref(snapshot_id: str) -> str:
    return f"{SNAPSHOT_IMAGE_REPOSITORY}:{snapshot_id}"


class DockerSnapshotRuntime:
    def __init__(self, docker_client) -> None:
        self._docker_client = docker_client

    def supports_create_snapshot(self) -> bool:
        return True

    def supports_snapshot_source_state(
        self,
        sandbox_id: str,
        state: str,
        *,
        namespace: str | None = None,
    ) -> bool:
        return state in {"Running", "Paused"}

    def supports_synchronous_create(self) -> bool:
        return False

    def create_snapshot_unsupported_message(self) -> str:
        return ""

    def preflight_create_snapshot(
        self,
        sandbox_id: str,
        *,
        namespace: str | None = None,
        mode: str | None = None,
    ) -> None:
        del namespace  # Docker snapshots are labeled by sandbox id only.
        reject_rootfs_only_mode("Docker snapshot images are full-only", mode)
        try:
            container = self._get_container_by_sandbox_id(sandbox_id)
        except (RuntimeError, ReadTimeout, ConnectTimeout, TimeoutError) as exc:
            raise SnapshotRuntimePreflightError(str(exc)) from exc

        try:
            self._ensure_gvisor_snapshot_safe(container, sandbox_id=sandbox_id)
            if self._has_lifecycle_transport_env(container):
                self._reject_mounted_lifecycle_config(container, sandbox_id=sandbox_id)
                diff_paths = self._read_diff_paths_best_effort(container)
                self._ensure_lifecycle_hooks_materialized(
                    container, diff_paths, sandbox_id=sandbox_id
                )
        except (SnapshotRuntimeUnsupportedError, SnapshotRuntimePreflightError):
            raise
        except Exception as exc:  # noqa: BLE001
            raise SnapshotRuntimePreflightError(
                f"Cannot verify snapshot runtime for sandbox {sandbox_id}."
            ) from exc

    def create_snapshot(
        self,
        snapshot_id: str,
        sandbox_id: str,
        *,
        namespace: str | None = None,
        mode: str | None = None,
    ) -> Optional[SnapshotRuntimeStatus]:
        del mode  # rootfsOnly is rejected in preflight; Docker commits are full.
        return self._create_snapshot(snapshot_id, sandbox_id)

    def get_snapshot_status(self, snapshot_id: str) -> Optional[SnapshotRuntimeStatus]:
        return None

    def delete_snapshot(
        self,
        snapshot_id: str,
        image: Optional[str] = None,
        *,
        namespace: str | None = None,
        source_sandbox_id: str | None = None,
    ) -> None:
        image_ref = image or build_snapshot_image_ref(snapshot_id)
        try:
            self._docker_client.images.remove(image=image_ref)
        except ImageNotFound:
            logger.info(f"Docker snapshot image {image_ref} already absent for snapshot {snapshot_id}")
            return
        except APIError as exc:
            if getattr(exc, "status_code", None) == status.HTTP_409_CONFLICT:
                logger.info(f"Docker snapshot image {image_ref} cannot be deleted due to conflict: {exc}")
                raise HTTPException(
                    status_code=status.HTTP_409_CONFLICT,
                    detail={
                        "code": "SNAPSHOT::DELETE_CONFLICT",
                        "message": "snapshot image cannot be deleted due to a conflict",
                    },
                ) from exc
            raise RuntimeError(
                f"{SandboxErrorCodes.IMAGE_REMOVE_ERROR}: "
                f"Failed to delete snapshot image {image_ref}: {exc}"
            ) from exc
        except DockerException as exc:
            raise RuntimeError(
                f"{SandboxErrorCodes.IMAGE_REMOVE_ERROR}: "
                f"Failed to delete snapshot image {image_ref}: {exc}"
            ) from exc

    def inspect_snapshot(
        self,
        snapshot_id: str,
        image: Optional[str] = None,
        *,
        namespace: str | None = None,
        source_sandbox_id: str | None = None,
    ) -> SnapshotRuntimeStatus:
        image_ref = image or build_snapshot_image_ref(snapshot_id)
        try:
            self._docker_client.images.get(image_ref)
        except ImageNotFound:
            return SnapshotRuntimeStatus(
                state=SnapshotState.FAILED,
                reason="snapshot_recovery_missing_image",
                message="Snapshot creation was interrupted and no snapshot image was found.",
            )
        except DockerException as exc:
            return SnapshotRuntimeStatus(
                state=SnapshotState.FAILED,
                reason="snapshot_recovery_inspect_failed",
                message=f"Failed to inspect snapshot image {image_ref}: {exc}",
            )
        except Exception as exc:  # noqa: BLE001
            logger.exception(
                f"Unexpected error inspecting Docker snapshot image "
                f"{image_ref} for snapshot {snapshot_id}: {exc}"
            )
            return SnapshotRuntimeStatus(
                state=SnapshotState.FAILED,
                reason="snapshot_recovery_inspect_failed",
                message=f"Failed to inspect snapshot image {image_ref}: {exc}",
            )

        return SnapshotRuntimeStatus(
            state=SnapshotState.READY,
            image=image_ref,
            reason="snapshot_recovery_ready",
            message="Recovered snapshot image after server restart.",
        )

    def _create_snapshot(
        self,
        snapshot_id: str,
        sandbox_id: str,
    ) -> SnapshotRuntimeStatus:
        image_ref = build_snapshot_image_ref(snapshot_id)

        try:
            container = self._get_container_by_sandbox_id(sandbox_id)
            self._ensure_gvisor_snapshot_safe(container, sandbox_id=sandbox_id)
            diff_paths = self._reject_gvisor_filestore_only_diff(container, sandbox_id=sandbox_id)
            commit_kwargs: dict[str, Any] = {
                "repository": SNAPSHOT_IMAGE_REPOSITORY,
                "tag": snapshot_id,
            }
            if self._has_lifecycle_transport_env(container):
                # Fail closed if lifecycle config lives on an excluded mount or if
                # execd has not materialized OPENSANDBOX_LIFECYCLE yet, then always
                # clear the one-shot transport env so snapshots can neither drop
                # pending hooks nor resurrect deleted ones.
                self._reject_mounted_lifecycle_config(container, sandbox_id=sandbox_id)
                self._ensure_lifecycle_hooks_materialized(
                    container, diff_paths, sandbox_id=sandbox_id
                )
                commit_kwargs["changes"] = [f"ENV {OPENSANDBOX_LIFECYCLE}="]
            container.commit(**commit_kwargs)
        except (ReadTimeout, ConnectTimeout, TimeoutError) as exc:
            logger.warning(
                f"Timed out creating Docker snapshot {snapshot_id} from sandbox {sandbox_id}: {exc}"
            )
            return SnapshotRuntimeStatus(
                state=SnapshotState.FAILED,
                reason="snapshot_runtime_timeout",
                message=self._format_timeout_message(exc),
            )
        except SnapshotRuntimeUnsupportedError as exc:
            logger.warning(
                f"Refusing Docker snapshot {snapshot_id} from sandbox {sandbox_id}: {exc}"
            )
            return SnapshotRuntimeStatus(
                state=SnapshotState.FAILED,
                reason="snapshot_runtime_unsupported",
                message=str(exc),
            )
        except SnapshotRuntimePreflightError as exc:
            logger.warning(
                f"Refusing Docker snapshot {snapshot_id} from sandbox {sandbox_id}: {exc}"
            )
            return SnapshotRuntimeStatus(
                state=SnapshotState.FAILED,
                reason="snapshot_runtime_not_ready",
                message=str(exc),
            )
        except Exception as exc:  # noqa: BLE001
            logger.exception(
                f"Failed to create Docker snapshot {snapshot_id} from sandbox {sandbox_id}: {exc}"
            )
            reason = "snapshot_runtime_timeout" if self._is_timeout_error(exc) else "snapshot_runtime_failed"
            message = self._format_timeout_message(exc) if reason == "snapshot_runtime_timeout" else str(exc)
            return SnapshotRuntimeStatus(
                state=SnapshotState.FAILED,
                reason=reason,
                message=message,
            )

        return SnapshotRuntimeStatus(
            state=SnapshotState.READY,
            image=image_ref,
            reason="snapshot_runtime_ready",
            message="Docker snapshot image created successfully.",
        )


    def _ensure_gvisor_snapshot_safe(self, container, *, sandbox_id: str) -> None:
        """Reject gVisor runtimes that keep writes outside Docker's commit view."""
        runtime_name, runtime_cfg = self._resolve_container_runtime(container)
        if runtime_cfg is None and not runtime_name:
            return

        path = None
        if isinstance(runtime_cfg, dict):
            path = runtime_cfg.get("path") or runtime_cfg.get("Path")
        if not _is_gvisor_runtime_path(path) and not _is_gvisor_runtime_path(runtime_name):
            return

        runtime_args = _runtime_args_list(runtime_cfg if isinstance(runtime_cfg, dict) else None)
        if _has_overlay2_none(runtime_args):
            return

        display = runtime_name or _basename(path) or "runsc"
        raise SnapshotRuntimeUnsupportedError(
            f"Docker runtime {display!r} is gVisor (runsc) without --overlay2=none; "
            f"docker commit would silently drop sandbox {sandbox_id} writes kept in "
            f"gVisor's root:self overlay. Configure the runtime with --overlay2=none "
            f"(see docs/guides/secure-container.md) before creating snapshots."
        )

    def _reject_gvisor_filestore_only_diff(
        self, container, *, sandbox_id: str
    ) -> list[str]:
        """Fail closed when the only visible diff is gVisor's opaque filestore.

        If the filesystem diff cannot be inspected at all, abort rather than
        proceeding to ``docker commit`` — the same fail-closed spirit as the
        gVisor overlay preflight. A denied/timed-out diff endpoint must not
        allow an incomplete snapshot to be published as READY.
        """
        try:
            if hasattr(container, "diff"):
                diff_entries = container.diff()
            else:
                api = getattr(self._docker_client, "api", None)
                if api is None or not hasattr(api, "diff"):
                    raise SnapshotRuntimeUnsupportedError(
                        f"Cannot inspect filesystem diff before snapshotting sandbox "
                        f"{sandbox_id}: Docker diff API is unavailable. Refusing to "
                        f"commit a potentially incomplete gVisor snapshot."
                    )
                container_id = getattr(container, "id", None) or getattr(container, "short_id", None)
                if not container_id:
                    raise SnapshotRuntimeUnsupportedError(
                        f"Cannot inspect filesystem diff before snapshotting sandbox "
                        f"{sandbox_id}: container id is missing. Refusing to commit a "
                        f"potentially incomplete gVisor snapshot."
                    )
                diff_entries = api.diff(container_id)
        except SnapshotRuntimeUnsupportedError:
            raise
        except Exception as exc:  # noqa: BLE001
            raise SnapshotRuntimeUnsupportedError(
                f"Cannot inspect filesystem diff before snapshotting sandbox "
                f"{sandbox_id}: {exc}. Refusing to commit a potentially incomplete "
                f"gVisor snapshot."
            ) from exc

        if not _is_gvisor_filestore_only_diff(diff_entries):
            return _diff_paths(diff_entries)

        raise SnapshotRuntimeUnsupportedError(
            f"Sandbox {sandbox_id} filesystem diff only lists gVisor filestore paths "
            f"({_GVISOR_FILESTORE_PREFIX}*); docker commit would produce an empty-looking "
            f"snapshot. Reconfigure the container runtime with --overlay2=none."
        )

    def _read_diff_paths_best_effort(self, container) -> list[str]:
        try:
            if hasattr(container, "diff"):
                return _diff_paths(container.diff())
            api = getattr(self._docker_client, "api", None)
            container_id = getattr(container, "id", None) or getattr(container, "short_id", None)
            if api is not None and hasattr(api, "diff") and container_id:
                return _diff_paths(api.diff(container_id))
        except Exception:  # noqa: BLE001
            return []
        return []

    @staticmethod
    def _has_lifecycle_transport_env(container) -> bool:
        attrs = getattr(container, "attrs", None) or {}
        env_list = (attrs.get("Config") or {}).get("Env")
        if not isinstance(env_list, list):
            return False
        transport_prefix = f"{OPENSANDBOX_LIFECYCLE}="
        return any(
            isinstance(entry, str)
            and entry.startswith(transport_prefix)
            and entry[len(transport_prefix) :].strip()
            for entry in env_list
        )

    @staticmethod
    def _reject_mounted_lifecycle_config(container, *, sandbox_id: str) -> None:
        """Reject snapshots when the persisted lifecycle config path lies on a mount.

        ``docker commit`` excludes bind, volume, and tmpfs mounts. Clearing
        ``OPENSANDBOX_LIFECYCLE`` when ``lifecycle.toml`` resides on a mount
        would leave restored sandboxes with neither the file nor the env.
        """
        attrs = getattr(container, "attrs", None) or {}
        mount_destinations: list[str] = []
        for mount in attrs.get("Mounts") or []:
            if isinstance(mount, dict):
                dest = mount.get("Destination")
                if isinstance(dest, str) and dest.startswith("/"):
                    mount_destinations.append(posixpath.normpath(dest))

        host_config = attrs.get("HostConfig") or {}
        tmpfs = host_config.get("Tmpfs")
        if isinstance(tmpfs, dict):
            for dest in tmpfs:
                if isinstance(dest, str) and dest.startswith("/"):
                    mount_destinations.append(posixpath.normpath(dest))

        if not mount_destinations:
            return

        config = attrs.get("Config") or {}
        env_list = config.get("Env") or []
        configured_path = ""
        home_env = ""
        for entry in env_list:
            if not isinstance(entry, str):
                continue
            if entry.startswith("EXECD_LIFECYCLE_CONFIG="):
                configured_path = entry[len("EXECD_LIFECYCLE_CONFIG=") :]
            elif entry.startswith("HOME="):
                home_env = entry[len("HOME=") :]

        candidates: list[str] = []
        if configured_path:
            working_dir = config.get("WorkingDir") or "/"
            if not isinstance(working_dir, str) or not working_dir.startswith("/"):
                working_dir = "/"
            candidates.append(
                posixpath.normpath(posixpath.join(working_dir, configured_path))
                if not configured_path.startswith("/")
                else posixpath.normpath(configured_path)
            )
        elif home_env and home_env.startswith("/"):
            candidates.append(
                posixpath.normpath(posixpath.join(home_env, ".execd", "lifecycle.toml"))
            )
        else:
            raw_user = str(config.get("User") or "").strip()
            username = raw_user.split(":", 1)[0]
            if username in {"", "0", "root"}:
                candidates.append("/root/.execd/lifecycle.toml")
            elif not username.isdigit():
                candidates.append(f"/home/{username}/.execd/lifecycle.toml")
            else:
                candidates.extend(["/home/.execd/lifecycle.toml", "/root/.execd/lifecycle.toml"])

        for target in candidates:
            for dest in mount_destinations:
                if target == dest or dest == "/" or target.startswith(dest + "/"):
                    raise SnapshotRuntimeUnsupportedError(
                        f"Sandbox {sandbox_id} stores lifecycle configuration at {target!r} "
                        f"under mounted path {dest!r}, which docker commit excludes."
                    )

    @classmethod
    def _ensure_lifecycle_hooks_materialized(
        cls,
        container,
        diff_paths: list[str],
        *,
        sandbox_id: str,
    ) -> None:
        if cls._is_lifecycle_materialized(container, diff_paths):
            return
        raise SnapshotRuntimePreflightError(
            f"Sandbox {sandbox_id} has not finished initializing lifecycle hooks "
            f"(or materialization cannot be verified while paused after log rotation); "
            f"retry snapshot after sandbox startup completes."
        )

    @classmethod
    def _is_lifecycle_materialized(
        cls, container, diff_paths: list[str]
    ) -> bool:
        """Return True only when execd is proven to have consumed OPENSANDBOX_LIFECYCLE.

        execd persists OPENSANDBOX_LIFECYCLE to lifecycle.toml (main.go:140)
        before logging startup (main.go:160). When this cannot be verified,
        snapshot creation fails closed rather than risking dropping pending
        hooks or resurrecting deleted ones.
        """
        if cls._logs_show_execd_past_load_config(container):
            return True

        attrs = getattr(container, "attrs", None) or {}
        state = attrs.get("State") or {}
        if not state.get("Paused", False) and hasattr(container, "top"):
            top_state = cls._inspect_execd_in_top(container)
            if top_state is False:
                return False
            if (
                top_state == "with_children"
                and not any("/execd-lifecycle." in path for path in diff_paths)
            ):
                return True

        # Fallback for minimal container stubs without top()/logs() support.
        if not hasattr(container, "top") and not hasattr(container, "logs"):
            env_list = (attrs.get("Config") or {}).get("Env") or []
            config_path_prefix = "EXECD_LIFECYCLE_CONFIG="
            configured_path = ""
            for entry in env_list:
                if isinstance(entry, str) and entry.startswith(config_path_prefix):
                    configured_path = entry[len(config_path_prefix) :]
            if configured_path:
                if configured_path.startswith("/"):
                    return posixpath.normpath(configured_path) in diff_paths
                return False
            return any(path.endswith("/.execd/lifecycle.toml") for path in diff_paths)

        return False

    @staticmethod
    def _inspect_execd_in_top(container) -> bool | str | None:
        """Inspect container.top() for a live execd process.

        Returns False when top() succeeds and no execd process is running,
        "with_children" when execd and at least one other process are running,
        True when execd is the sole process, or None if top() is unavailable.
        """
        try:
            top_data = container.top()
        except Exception:  # noqa: BLE001
            return None
        if not isinstance(top_data, dict):
            return None
        processes = top_data.get("Processes")
        if not isinstance(processes, list):
            return None

        titles = top_data.get("Titles")
        cmd_idx = -1
        if isinstance(titles, list):
            for idx, title in enumerate(titles):
                if isinstance(title, str) and title.strip().upper() in {"CMD", "COMMAND"}:
                    cmd_idx = idx
                    break

        has_execd = False
        other_processes = 0
        for row in processes:
            if not isinstance(row, (list, tuple)) or not row:
                continue
            try:
                cmd = row[cmd_idx]
            except IndexError:
                continue
            if not isinstance(cmd, str) or not cmd.strip():
                continue
            argv0 = cmd.strip().split()[0]
            if argv0 == "execd" or argv0.endswith("/execd"):
                has_execd = True
            else:
                other_processes += 1

        if not has_execd:
            return False
        return "with_children" if other_processes > 0 else True

    @staticmethod
    def _logs_show_execd_past_load_config(container) -> bool:
        """Stream container logs in O(1) memory to check if execd passed LoadConfig."""
        if not hasattr(container, "logs"):
            return False
        max_scan_bytes = 64 * 1024 * 1024
        markers = (b"isolation: available=", b"execd: listening on ")
        overlap_len = max(len(m) for m in markers) - 1
        stream = None
        try:
            try:
                raw = container.logs(stream=True, follow=False)
            except TypeError:
                raw = container.logs()

            if isinstance(raw, (bytes, bytearray)):
                blob = bytes(memoryview(raw)[:max_scan_bytes])
                return any(marker in blob for marker in markers)
            if isinstance(raw, str):
                blob = raw.encode("utf-8", errors="replace")[:max_scan_bytes]
                return any(marker in blob for marker in markers)

            stream = raw
            tail = b""
            scanned = 0
            for chunk in stream:
                if isinstance(chunk, str):
                    data = chunk.encode("utf-8", errors="replace")
                elif isinstance(chunk, (bytes, bytearray)):
                    data = bytes(chunk)
                else:
                    continue
                if not data:
                    continue
                remaining = max_scan_bytes - scanned
                if remaining <= 0:
                    break
                if len(data) > remaining:
                    data = data[:remaining]
                window = tail + data
                if any(marker in window for marker in markers):
                    return True
                scanned += len(data)
                tail = window[-overlap_len:] if overlap_len > 0 else b""
                if scanned >= max_scan_bytes:
                    break
        except Exception:  # noqa: BLE001
            return False
        finally:
            if stream is not None and hasattr(stream, "close"):
                try:
                    stream.close()
                except Exception:  # noqa: BLE001
                    pass
        return False

    def _resolve_container_runtime(self, container) -> tuple[str | None, dict | None]:
        attrs = getattr(container, "attrs", None) or {}
        host_config = attrs.get("HostConfig") or {}
        runtime_name = host_config.get("Runtime") or host_config.get("runtime")
        if isinstance(runtime_name, str):
            runtime_name = runtime_name.strip() or None
        else:
            runtime_name = None

        try:
            info = self._docker_client.info()
        except Exception as exc:  # noqa: BLE001
            raise SnapshotRuntimePreflightError(
                f"Cannot read Docker daemon info to resolve container runtime: {exc}"
            ) from exc

        if not isinstance(info, dict):
            info = {}

        if not runtime_name:
            default_runtime = info.get("DefaultRuntime") or info.get("defaultRuntime")
            if isinstance(default_runtime, str) and default_runtime.strip():
                runtime_name = default_runtime.strip()

        runtimes = info.get("Runtimes") or {}
        runtime_cfg = None
        if runtime_name and isinstance(runtimes, dict):
            cfg = runtimes.get(runtime_name)
            if isinstance(cfg, dict):
                runtime_cfg = cfg

        return runtime_name, runtime_cfg

    def _get_container_by_sandbox_id(self, sandbox_id: str):
        label_selector = f"{SANDBOX_ID_LABEL}={sandbox_id}"
        try:
            containers = self._docker_client.containers.list(
                all=True,
                filters={"label": label_selector},
            )
        except DockerNotFound as exc:
            # Container disappeared between the list summary and the
            # follow-up inspect (docker-py issues one inspect per matched
            # container). Treat this as sandbox not found.
            raise RuntimeError(
                f"{SandboxErrorCodes.SANDBOX_NOT_FOUND}: Sandbox {sandbox_id} not found."
            ) from exc
        except DockerException as exc:
            raise RuntimeError(
                f"{SandboxErrorCodes.CONTAINER_QUERY_FAILED}: "
                f"Failed to query sandbox containers: {exc}"
            ) from exc

        if not containers:
            raise RuntimeError(
                f"{SandboxErrorCodes.SANDBOX_NOT_FOUND}: Sandbox {sandbox_id} not found."
            )

        return containers[0]

    def _format_timeout_message(self, exc: Exception) -> str:
        timeout_seconds = getattr(getattr(self._docker_client, "api", None), "timeout", None)
        if timeout_seconds is None:
            return f"Docker snapshot creation timed out: {exc}"
        return f"Docker snapshot creation timed out after {timeout_seconds} seconds: {exc}"

    @staticmethod
    def _is_timeout_error(exc: Exception) -> bool:
        return "timed out" in str(exc).lower()


__all__ = [
    "DockerSnapshotRuntime",
    "SNAPSHOT_IMAGE_REPOSITORY",
    "build_snapshot_image_ref",
]
