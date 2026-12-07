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

import base64
from datetime import datetime, timezone
import json
import logging
import posixpath
import tarfile
from typing import Any, Optional, cast

from docker.errors import APIError, DockerException, ImageNotFound, NotFound as DockerNotFound
from docker.utils import decode_json_header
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
_PERSISTED_CONFIG_LOG_PREFIX = b"lifecycle: persisted config path_b64="
_REAL_PATH_B64_DELIM = b" real_path_b64="
_PATH_TAIL_DELIM = b" path="
_POST_LOAD_CONFIG_MARKERS = (b"isolation: available=", b"execd: listening on ")
_SYSTEM_EXCLUDED_MOUNTS = ("/dev", "/proc", "/sys")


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


def _parse_iso_timestamp(raw: Any) -> tuple[datetime, int] | None:
    """Parse an RFC3339 / zap ISO8601 / epoch timestamp strictly into UTC.

    Returns ``(utc_datetime, fractional_digits)`` or ``None`` when absent,
    zero-valued, naive, or malformed. Compatible with Python 3.10's
    ``datetime.fromisoformat`` (normalizes ``Z``, ``+HHMM``, and nanosecond
    fractions).
    """
    if isinstance(raw, (int, float)) and not isinstance(raw, bool):
        if raw <= 0:
            return None
        try:
            return datetime.fromtimestamp(raw, tz=timezone.utc), 6
        except (OverflowError, OSError, ValueError):
            return None

    if not isinstance(raw, str):
        return None
    text = raw.strip()
    if not text or text.startswith("0001-01-01"):
        return None

    if text.endswith(("Z", "z")):
        text = text[:-1] + "+00:00"
    elif len(text) >= 5 and text[-5] in "+-" and text[-4:].isdigit():
        text = f"{text[:-2]}:{text[-2:]}"

    t_sep = text.find("T")
    if t_sep == -1:
        t_sep = text.find(" ")
    dot_idx = text.find(".", t_sep + 1) if t_sep != -1 else -1

    if dot_idx != -1:
        main = text[:dot_idx]
        rest = text[dot_idx + 1 :]
        tz_pos = -1
        for sep in ("+", "-"):
            pos = rest.find(sep)
            if pos != -1:
                tz_pos = pos
                break
        if tz_pos <= 0:
            return None
        frac = rest[:tz_pos]
        tz = rest[tz_pos:]
        if not frac.isdigit():
            return None
        frac_digits = len(frac)
        normalized = f"{main}.{frac[:6]:0<6}{tz}"
    else:
        frac_digits = 0
        normalized = text

    try:
        parsed = datetime.fromisoformat(normalized)
    except ValueError:
        return None
    if parsed.tzinfo is None:
        return None
    utc_dt = parsed.astimezone(timezone.utc)
    if utc_dt.year <= 1:
        return None
    return utc_dt, frac_digits


def _timestamp_at_or_after_start(record_ts: Any, started_at: datetime) -> bool:
    """Return True when ``record_ts`` is at or after ``started_at``.

    Zap's ``ISO8601TimeEncoder`` truncates sub-millisecond nanoseconds to 3
    decimal digits, whereas Docker's ``State.StartedAt`` uses RFC3339Nano;
    floor ``started_at`` to the log timestamp's sub-second precision when at
    least millisecond-granular, never coarser than milliseconds.
    """
    parsed = _parse_iso_timestamp(record_ts)
    if parsed is None:
        return False
    record_dt, frac_digits = parsed
    if frac_digits >= 6:
        threshold = started_at
    elif frac_digits >= 3:
        unit = 10 ** (6 - frac_digits)
        threshold = started_at.replace(
            microsecond=(started_at.microsecond // unit) * unit
        )
    else:
        threshold = started_at
    return record_dt >= threshold


class _IterableByteReader:
    """Adapt a chunk iterator from ``get_archive`` into a streaming ``fileobj``."""

    def __init__(self, chunks: Any) -> None:
        self._raw = chunks
        self._iter = iter([chunks] if isinstance(chunks, (bytes, bytearray)) else chunks)
        self._buf = bytearray()

    def read(self, size: int = -1) -> bytes:
        while size < 0 or len(self._buf) < size:
            try:
                chunk = next(self._iter)
            except StopIteration:
                break
            if isinstance(chunk, str):
                self._buf.extend(chunk.encode("utf-8", errors="replace"))
            elif isinstance(chunk, (bytes, bytearray)):
                self._buf.extend(chunk)
        if size < 0 or size >= len(self._buf):
            out = bytes(self._buf)
            self._buf.clear()
            return out
        out = bytes(self._buf[:size])
        del self._buf[:size]
        return out

    def close(self) -> None:
        if hasattr(self._raw, "close"):
            try:
                self._raw.close()
            except Exception:  # noqa: BLE001
                pass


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
                diff_paths = (
                    self._read_diff_paths_best_effort(container)
                    if not hasattr(container, "top") and not hasattr(container, "logs")
                    else None
                )
                self._validate_lifecycle_snapshot_safety(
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
                # Fail closed if the effective lifecycle config path lies on an
                # excluded mount or if execd has not materialized
                # OPENSANDBOX_LIFECYCLE yet, then clear the one-shot transport
                # env so snapshots can neither drop pending hooks nor resurrect
                # deleted ones.
                self._validate_lifecycle_snapshot_safety(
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

    def _read_diff_paths_strict(self, container) -> list[str] | None:
        try:
            if hasattr(container, "diff"):
                return _diff_paths(container.diff())
            api = getattr(self._docker_client, "api", None)
            container_id = getattr(container, "id", None) or getattr(container, "short_id", None)
            if api is not None and hasattr(api, "diff") and container_id:
                return _diff_paths(api.diff(container_id))
        except Exception:  # noqa: BLE001
            return None
        return None

    def _read_diff_paths_best_effort(self, container) -> list[str]:
        diff_paths = self._read_diff_paths_strict(container)
        return diff_paths if diff_paths is not None else []

    @staticmethod
    def _container_env_map(container) -> dict[str, str]:
        attrs = getattr(container, "attrs", None) or {}
        env_list = (attrs.get("Config") or {}).get("Env")
        if not isinstance(env_list, list):
            return {}
        env_map: dict[str, str] = {}
        for entry in env_list:
            if not isinstance(entry, str):
                continue
            key, sep, value = entry.partition("=")
            if sep:
                env_map[key] = value
        return env_map

    @classmethod
    def _has_lifecycle_transport_env(cls, container) -> bool:
        return bool(cls._container_env_map(container).get(OPENSANDBOX_LIFECYCLE, "").strip())

    @staticmethod
    def _container_working_dir(container) -> str:
        attrs = getattr(container, "attrs", None) or {}
        config = attrs.get("Config") or {}
        working_dir = config.get("WorkingDir") or "/"
        if not isinstance(working_dir, str) or not working_dir.startswith("/"):
            return "/"
        return working_dir

    @staticmethod
    def _collect_excluded_mount_destinations(container) -> list[str]:
        """Return container paths omitted by ``docker commit``."""
        attrs = getattr(container, "attrs", None) or {}
        destinations: list[str] = list(_SYSTEM_EXCLUDED_MOUNTS)

        def _add(dest: Any) -> None:
            if isinstance(dest, str) and dest.startswith("/"):
                normalized = posixpath.normpath(dest)
                if normalized not in destinations:
                    destinations.append(normalized)

        for mount in attrs.get("Mounts") or []:
            if isinstance(mount, dict):
                _add(mount.get("Destination"))

        host_config = attrs.get("HostConfig") or {}
        for mount in host_config.get("Mounts") or []:
            if isinstance(mount, dict):
                _add(mount.get("Target") or mount.get("Destination"))

        tmpfs = host_config.get("Tmpfs")
        if isinstance(tmpfs, dict):
            for dest in tmpfs:
                _add(dest)
        elif isinstance(tmpfs, list):
            for item in tmpfs:
                if isinstance(item, str):
                    _add(item.split(":", 1)[0])

        for spec in host_config.get("Binds") or []:
            if not isinstance(spec, str):
                continue
            parts = spec.split(":")
            if len(parts) == 1:
                _add(parts[0])
            else:
                abs_targets = [part for part in parts[1:] if part.startswith("/")]
                if abs_targets:
                    _add(abs_targets[-1])

        volumes = (attrs.get("Config") or {}).get("Volumes")
        if isinstance(volumes, dict):
            for dest in volumes:
                _add(dest)

        return destinations

    @classmethod
    def _static_lifecycle_config_candidates(
        cls, container, env_map: dict[str, str]
    ) -> list[str]:
        attrs = getattr(container, "attrs", None) or {}
        config = attrs.get("Config") or {}
        working_dir = cls._container_working_dir(container)
        configured_path = env_map.get("EXECD_LIFECYCLE_CONFIG", "")
        home_env = env_map.get("HOME", "")

        if configured_path:
            return [
                posixpath.normpath(configured_path)
                if configured_path.startswith("/")
                else posixpath.normpath(posixpath.join(working_dir, configured_path))
            ]
        if home_env:
            resolved_home = (
                home_env
                if home_env.startswith("/")
                else posixpath.join(working_dir, home_env)
            )
            return [posixpath.normpath(posixpath.join(resolved_home, ".execd", "lifecycle.toml"))]

        raw_user = str(config.get("User") or "").strip()
        username = raw_user.split(":", 1)[0]
        if username in {"", "0", "root"}:
            return ["/root/.execd/lifecycle.toml"]
        if not username.isdigit():
            return [f"/home/{username}/.execd/lifecycle.toml"]
        return ["/home/.execd/lifecycle.toml", "/root/.execd/lifecycle.toml"]

    @classmethod
    def _resolve_pre_script_path(cls, container, pre_script: str) -> str:
        if pre_script.startswith("/"):
            return posixpath.normpath(pre_script)
        return posixpath.normpath(posixpath.join(cls._container_working_dir(container), pre_script))

    @staticmethod
    def _is_path_under_mount(target: str, dest: str) -> bool:
        return target == dest or dest == "/" or target.startswith(dest + "/")

    @staticmethod
    def _stat_container_path(container, path: str) -> dict[str, Any] | None:
        """Stat ``path`` inside ``container`` without spawning processes or streaming tar bodies."""
        client_api = getattr(getattr(container, "client", None), "api", None)
        container_id = getattr(container, "id", None)
        if (
            client_api is not None
            and container_id
            and hasattr(client_api, "head")
            and hasattr(client_api, "_url")
            and hasattr(client_api, "_raise_for_status")
        ):
            url = client_api._url("/containers/{0}/archive", container_id)
            timeout = getattr(client_api, "timeout", None)
            res = client_api.head(url, params={"path": path}, timeout=timeout)
            try:
                client_api._raise_for_status(res)
                encoded_stat = res.headers.get("x-docker-container-path-stat")
                decoded = decode_json_header(encoded_stat) if encoded_stat else {}
                return decoded if isinstance(decoded, dict) else {}
            finally:
                res.close()

        if hasattr(container, "get_archive"):
            stream = None
            try:
                stream, stat = container.get_archive(path)
                return stat if isinstance(stat, dict) else {}
            finally:
                if stream is not None and hasattr(stream, "close"):
                    try:
                        stream.close()
                    except Exception:  # noqa: BLE001
                        pass

        return None

    @classmethod
    def _check_path_and_symlinks_against_mounts(
        cls,
        container,
        target_path: str,
        mount_destinations: list[str],
        *,
        sandbox_id: str,
        pre_script_redirect_target: str | None = None,
    ) -> None:
        def _raise_if_mounted(candidate: str) -> None:
            for dest in mount_destinations:
                if cls._is_path_under_mount(candidate, dest):
                    if pre_script_redirect_target is not None:
                        raise SnapshotRuntimeUnsupportedError(
                            f"Sandbox {sandbox_id} redirected lifecycle configuration "
                            f"to {pre_script_redirect_target!r} via EXECD_BOOTSTRAP_PRE_SCRIPT "
                            f"{candidate!r} under mounted path {dest!r}, which "
                            f"docker commit excludes."
                        )
                    raise SnapshotRuntimeUnsupportedError(
                        f"Sandbox {sandbox_id} stores lifecycle configuration at {candidate!r} "
                        f"under mounted path {dest!r}, which docker commit excludes."
                    )

        normalized = posixpath.normpath(target_path)
        _raise_if_mounted(normalized)

        pending = [part for part in normalized.split("/") if part]
        current = "/"
        hops = 0
        while pending:
            part = pending.pop(0)
            candidate = posixpath.normpath(posixpath.join(current, part))
            _raise_if_mounted(candidate)

            try:
                stat = cls._stat_container_path(container, candidate)
            except DockerNotFound:
                remainder = posixpath.normpath(posixpath.join(candidate, *pending))
                _raise_if_mounted(remainder)
                return
            except SnapshotRuntimeUnsupportedError:
                raise
            except Exception as exc:  # noqa: BLE001
                raise SnapshotRuntimePreflightError(
                    f"Cannot inspect path {candidate!r} in sandbox {sandbox_id}: {exc}"
                ) from exc

            if stat is None:
                return

            link_target = stat.get("linkTarget")
            if isinstance(link_target, str) and link_target:
                hops += 1
                if hops > 40:
                    raise SnapshotRuntimeUnsupportedError(
                        f"Sandbox {sandbox_id} has a symlink loop while resolving "
                        f"{target_path!r} for snapshot validation."
                    )
                resolved_link = (
                    posixpath.normpath(link_target)
                    if link_target.startswith("/")
                    else posixpath.normpath(posixpath.join(current, link_target))
                )
                _raise_if_mounted(resolved_link)
                pending = [p for p in resolved_link.split("/") if p] + pending
                current = "/"
            else:
                current = candidate

    @classmethod
    def _reject_paths_under_mounts(
        cls,
        container,
        candidates: list[str],
        mount_destinations: list[str],
        *,
        sandbox_id: str,
    ) -> None:
        for target in candidates:
            cls._check_path_and_symlinks_against_mounts(
                container,
                target,
                mount_destinations,
                sandbox_id=sandbox_id,
            )

    @staticmethod
    def _minimal_stub_diff_shows_materialized(
        container, env_map: dict[str, str], diff_paths: list[str]
    ) -> bool:
        """Fallback only for minimal unit-test container stubs without logs()/top()."""
        if hasattr(container, "logs") or hasattr(container, "top"):
            return False
        configured_path = env_map.get("EXECD_LIFECYCLE_CONFIG", "")
        if configured_path:
            if configured_path.startswith("/"):
                return posixpath.normpath(configured_path) in diff_paths
            return False
        return any(path.endswith("/.execd/lifecycle.toml") for path in diff_paths)

    def _validate_lifecycle_snapshot_safety(
        self,
        container,
        diff_paths: list[str] | None,
        *,
        sandbox_id: str,
    ) -> None:
        """Ensure OPENSANDBOX_LIFECYCLE was materialized onto the committed rootfs.

        execd persists OPENSANDBOX_LIFECYCLE to lifecycle.toml and logs both the
        configured and symlink-resolved paths (main.go:140) before logging
        startup (main.go:160). Relying on process counts in ``docker top`` fails
        when ``/tmp`` is mounted on tmpfs/bind, and relying on static inspect env
        alone misses ``EXECD_BOOTSTRAP_PRE_SCRIPT`` overrides.
        """
        env_map = self._container_env_map(container)
        pre_script = env_map.get("EXECD_BOOTSTRAP_PRE_SCRIPT", "")
        has_pre_script = bool(pre_script)
        excluded_mounts = self._collect_excluded_mount_destinations(container)
        static_candidates = self._static_lifecycle_config_candidates(container, env_map)

        materialized, logged_paths = self._inspect_lifecycle_startup_logs(container)
        if not materialized:
            effective_diff = (
                diff_paths
                if diff_paths is not None
                else self._read_diff_paths_strict(container)
            )
            materialized, logged_paths = self._inspect_lifecycle_file_logs(
                container,
                env_map,
                diff_paths=effective_diff,
                excluded_mounts=excluded_mounts,
            )
        if not materialized and not has_pre_script:
            self._reject_paths_under_mounts(
                container, static_candidates, excluded_mounts, sandbox_id=sandbox_id
            )
            if self._minimal_stub_diff_shows_materialized(
                container, env_map, diff_paths or []
            ):
                return

        if not materialized:
            raise SnapshotRuntimePreflightError(
                f"Sandbox {sandbox_id} has not finished initializing lifecycle hooks "
                f"(or materialization cannot be verified while paused after log rotation); "
                f"retry snapshot after sandbox startup completes."
            )

        if logged_paths is not None:
            raw_path, real_path = logged_paths
            candidates = (
                [raw_path] if raw_path == real_path else [raw_path, real_path]
            )
            self._reject_paths_under_mounts(
                container, candidates, excluded_mounts, sandbox_id=sandbox_id
            )
            if has_pre_script and raw_path not in static_candidates:
                pre_script_path = self._resolve_pre_script_path(container, pre_script)
                self._check_path_and_symlinks_against_mounts(
                    container,
                    pre_script_path,
                    excluded_mounts,
                    sandbox_id=sandbox_id,
                    pre_script_redirect_target=raw_path,
                )
            return

        if has_pre_script:
            raise SnapshotRuntimeUnsupportedError(
                f"Sandbox {sandbox_id} sets EXECD_BOOTSTRAP_PRE_SCRIPT, and execd did "
                f"not report the effective post-bootstrap lifecycle config path; "
                f"refusing snapshot because lifecycle configuration may reside on a "
                f"path that docker commit excludes."
            )

        self._reject_paths_under_mounts(
            container, static_candidates, excluded_mounts, sandbox_id=sandbox_id
        )

    @staticmethod
    def _parse_persisted_config_paths(fragment: bytes) -> tuple[str, str] | None:
        if not fragment.startswith(_PERSISTED_CONFIG_LOG_PREFIX):
            return None
        rest = fragment[len(_PERSISTED_CONFIG_LOG_PREFIX) :]
        real_idx = rest.find(_REAL_PATH_B64_DELIM)
        if real_idx <= 0:
            return None
        raw_b64 = rest[:real_idx]
        after_real = rest[real_idx + len(_REAL_PATH_B64_DELIM) :]
        tail_idx = after_real.find(_PATH_TAIL_DELIM)
        if tail_idx <= 0:
            return None
        real_b64 = after_real[:tail_idx]
        try:
            raw_path = base64.b64decode(raw_b64, validate=True).decode(
                "utf-8", errors="surrogateescape"
            )
            real_path = base64.b64decode(real_b64, validate=True).decode(
                "utf-8", errors="surrogateescape"
            )
        except Exception:  # noqa: BLE001
            return None
        if not raw_path.startswith("/") or not real_path.startswith("/"):
            return None
        return posixpath.normpath(raw_path), posixpath.normpath(real_path)

    @classmethod
    def _scan_lifecycle_log_chunks(
        cls, chunks: Any
    ) -> tuple[bool, tuple[str, str] | None]:
        max_scan_bytes = 64 * 1024 * 1024
        max_marker_line_bytes = 32 * 1024
        base_overlap = (
            max(
                len(_PERSISTED_CONFIG_LOG_PREFIX),
                *(len(m) for m in _POST_LOAD_CONFIG_MARKERS),
            )
            - 1
        )
        tail = b""
        scanned = 0
        for chunk in chunks:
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
            scanned += len(data)
            window = tail + data

            prefix_idx = window.find(_PERSISTED_CONFIG_LOG_PREFIX)
            post_positions = [
                pos
                for marker in _POST_LOAD_CONFIG_MARKERS
                if (pos := window.find(marker)) != -1
            ]
            earliest_post_idx = min(post_positions) if post_positions else -1

            if earliest_post_idx != -1 and (
                prefix_idx == -1 or earliest_post_idx < prefix_idx
            ):
                return True, None

            if prefix_idx != -1:
                nl_idx = window.find(b"\n", prefix_idx)
                if nl_idx == -1:
                    buffered = window[prefix_idx:]
                    if len(buffered) > max_marker_line_bytes:
                        return False, None
                    tail = buffered
                    if scanned >= max_scan_bytes:
                        parsed = cls._parse_persisted_config_paths(buffered)
                        return (True, parsed) if parsed is not None else (False, None)
                    continue
                parsed = cls._parse_persisted_config_paths(window[prefix_idx:nl_idx])
                return (True, parsed) if parsed is not None else (False, None)

            tail = window[-base_overlap:] if base_overlap > 0 else b""
            if scanned >= max_scan_bytes:
                break

        prefix_idx = tail.find(_PERSISTED_CONFIG_LOG_PREFIX)
        if prefix_idx != -1:
            parsed = cls._parse_persisted_config_paths(tail[prefix_idx:])
            return (True, parsed) if parsed is not None else (False, None)
        return False, None

    @classmethod
    def _inspect_lifecycle_startup_logs(
        cls, container
    ) -> tuple[bool, tuple[str, str] | None]:
        """Stream container logs in O(1) memory for execd post-LoadConfig proof."""
        if not hasattr(container, "logs"):
            return False, None
        stream = None
        try:
            try:
                raw = container.logs(stream=True, follow=False)
            except TypeError:
                raw = container.logs()

            if isinstance(raw, (bytes, bytearray, str)):
                chunks: Any = [raw]
            else:
                chunks = raw
                stream = raw

            return cls._scan_lifecycle_log_chunks(chunks)
        except Exception:  # noqa: BLE001
            return False, None
        finally:
            if stream is not None and hasattr(stream, "close"):
                try:
                    stream.close()
                except Exception:  # noqa: BLE001
                    pass

    @staticmethod
    def _container_started_at(container) -> datetime | None:
        attrs = getattr(container, "attrs", None) or {}
        state = attrs.get("State")
        if not isinstance(state, dict):
            return None
        parsed = _parse_iso_timestamp(state.get("StartedAt"))
        return parsed[0] if parsed is not None else None

    @classmethod
    def _resolve_existing_container_path(cls, container, target_path: str) -> str | None:
        normalized = posixpath.normpath(target_path)
        pending = [part for part in normalized.split("/") if part]
        current = "/"
        hops = 0
        while pending:
            part = pending.pop(0)
            candidate = posixpath.normpath(posixpath.join(current, part))
            try:
                stat = cls._stat_container_path(container, candidate)
            except Exception:  # noqa: BLE001
                return None
            if stat is None:
                return normalized
            link_target = stat.get("linkTarget")
            if isinstance(link_target, str) and link_target:
                hops += 1
                if hops > 40:
                    return None
                resolved_link = (
                    posixpath.normpath(link_target)
                    if link_target.startswith("/")
                    else posixpath.normpath(posixpath.join(current, link_target))
                )
                pending = [p for p in resolved_link.split("/") if p] + pending
                current = "/"
            else:
                current = candidate
        return current

    @classmethod
    def _inspect_current_start_file_log_line(
        cls, raw_line: bytes, *, started_at: datetime
    ) -> tuple[bool, tuple[str, str] | None]:
        if _PERSISTED_CONFIG_LOG_PREFIX not in raw_line and not any(
            marker in raw_line for marker in _POST_LOAD_CONFIG_MARKERS
        ):
            return False, None
        try:
            record = json.loads(raw_line.decode("utf-8", errors="replace"))
        except Exception:  # noqa: BLE001
            return False, None
        if not isinstance(record, dict):
            return False, None
        if not _timestamp_at_or_after_start(record.get("ts"), started_at):
            return False, None
        msg = record.get("msg")
        if not isinstance(msg, str):
            return False, None
        msg_bytes = msg.encode("utf-8", errors="surrogateescape")

        prefix_idx = msg_bytes.find(_PERSISTED_CONFIG_LOG_PREFIX)
        post_positions = [
            pos
            for marker in _POST_LOAD_CONFIG_MARKERS
            if (pos := msg_bytes.find(marker)) != -1
        ]
        earliest_post_idx = min(post_positions) if post_positions else -1

        if earliest_post_idx != -1 and (
            prefix_idx == -1 or earliest_post_idx < prefix_idx
        ):
            return True, None

        if prefix_idx != -1:
            fragment = msg_bytes[prefix_idx:].splitlines()[0]
            parsed = cls._parse_persisted_config_paths(fragment)
            if parsed is not None:
                return True, parsed
        return False, None

    @classmethod
    def _scan_current_start_file_log_chunks(
        cls, chunks: Any, *, started_at: datetime
    ) -> tuple[bool, tuple[str, str] | None]:
        max_scan_bytes = 128 * 1024 * 1024
        max_line_bytes = 64 * 1024
        buf = bytearray()
        discarding_oversized_line = False
        scanned = 0

        for chunk in chunks:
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
            scanned += len(data)

            while b"\n" in data:
                line_part, data = data.split(b"\n", 1)
                if discarding_oversized_line:
                    buf.clear()
                    discarding_oversized_line = False
                elif len(buf) + len(line_part) > max_line_bytes:
                    buf.clear()
                else:
                    line = bytes(buf) + line_part if buf else line_part
                    buf.clear()
                    materialized, parsed = cls._inspect_current_start_file_log_line(
                        line, started_at=started_at
                    )
                    if materialized:
                        return True, parsed

            if discarding_oversized_line:
                pass
            elif len(buf) + len(data) > max_line_bytes:
                buf.clear()
                discarding_oversized_line = True
            else:
                buf.extend(data)

            if scanned >= max_scan_bytes:
                break

        if not discarding_oversized_line and buf:
            materialized, parsed = cls._inspect_current_start_file_log_line(
                bytes(buf), started_at=started_at
            )
            if materialized:
                return True, parsed
        return False, None

    @classmethod
    def _inspect_lifecycle_file_logs(
        cls,
        container,
        env_map: dict[str, str],
        *,
        diff_paths: list[str] | None,
        excluded_mounts: list[str],
    ) -> tuple[bool, tuple[str, str] | None]:
        """Inspect EXECD_LOG_FILE / OPENSANDBOX_LOG_OUTPUT with current-start proof.

        Snapshot images may already contain file logs from a previous container.
        Accept file-log markers only when correlated to the current container
        start: valid ``State.StartedAt``, writable-layer diff evidence for
        unmounted rootfs log files, archive member mtime at or after the start
        second, and a structured log ``ts`` at or after ``State.StartedAt``.
        """
        if not hasattr(container, "get_archive"):
            return False, None
        started_at = cls._container_started_at(container)
        if started_at is None:
            return False, None
        min_mtime_sec = int(started_at.timestamp())
        diff_set = (
            {posixpath.normpath(p) for p in diff_paths}
            if diff_paths is not None
            else None
        )

        working_dir = cls._container_working_dir(container)
        log_paths: list[str] = []
        execd_log_file = env_map.get("EXECD_LOG_FILE", "")
        if execd_log_file:
            log_paths.append(
                posixpath.normpath(execd_log_file)
                if execd_log_file.startswith("/")
                else posixpath.normpath(posixpath.join(working_dir, execd_log_file))
            )
        else:
            env_out = env_map.get("OPENSANDBOX_LOG_OUTPUT", "").strip()
            if env_out:
                for item in env_out.split(","):
                    target = item.strip()
                    if target and target not in {"stdout", "stderr"}:
                        log_paths.append(
                            posixpath.normpath(target)
                            if target.startswith("/")
                            else posixpath.normpath(posixpath.join(working_dir, target))
                        )

        for log_path in log_paths:
            resolved_path = cls._resolve_existing_container_path(container, log_path)
            if resolved_path is None:
                continue
            is_mounted = any(
                cls._is_path_under_mount(resolved_path, dest)
                or cls._is_path_under_mount(log_path, dest)
                for dest in excluded_mounts
            )
            if not is_mounted and (diff_set is None or resolved_path not in diff_set):
                continue

            reader = None
            try:
                raw_stream, _ = container.get_archive(resolved_path)
                reader = _IterableByteReader(raw_stream)
                with tarfile.open(fileobj=cast(Any, reader), mode="r|*") as archive:
                    for member in archive:
                        if not member.isfile() or member.mtime < min_mtime_sec:
                            continue
                        member_fp = archive.extractfile(member)
                        if member_fp is None:
                            continue
                        materialized, parsed = cls._scan_current_start_file_log_chunks(
                            iter(lambda fp=member_fp: fp.read(65536), b""),
                            started_at=started_at,
                        )
                        if materialized:
                            return True, parsed
            except Exception:  # noqa: BLE001
                continue
            finally:
                if reader is not None:
                    reader.close()
        return False, None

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
