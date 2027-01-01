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

"""OSSFS-specific Docker runtime behaviors."""

from __future__ import annotations

import hashlib
import hmac
import logging
import os
import posixpath
import re
import subprocess
import tempfile
from contextlib import contextmanager
from threading import Lock
from typing import TYPE_CHECKING, Any, Iterator, Optional
from uuid import uuid4

from fastapi import HTTPException, status

from opensandbox_server.services.constants import SandboxErrorCodes
from opensandbox_server.services.helpers import normalize_external_endpoint_url

logger = logging.getLogger(__name__)


class OSSFSMixin:
    if TYPE_CHECKING:
        from opensandbox_server.config import AppConfig

        app_config: AppConfig
        _ossfs_mount_lock: Lock
        _ossfs_mount_ref_counts: dict[str, int]
        _ossfs_mount_fingerprints: dict[str, str]
        _ossfs_path_locks: Any

    @staticmethod
    def _validate_bucket_name(bucket: str) -> None:
        """Validate OSS bucket name to prevent command injection."""
        if not bucket or not isinstance(bucket, str):
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": "OSSFS bucket name cannot be empty.",
                },
            )
        if not re.fullmatch(r'^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$', bucket):
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": (
                        f"Invalid bucket name '{bucket}'. Bucket names must be 3-63 characters, "
                        "contain only lowercase letters, numbers, and hyphens, "
                        "and start/end with a letter or number."
                    ),
                },
            )

    @staticmethod
    def _validate_ossfs_option(option: str) -> None:
        """Validate OSSFS option to prevent command injection."""
        dangerous_chars = [';', '&', '|', '`', '$', '(', ')', '<', '>', '\n', '\r', '\x00']
        for char in dangerous_chars:
            if char in option:
                raise HTTPException(
                    status_code=status.HTTP_400_BAD_REQUEST,
                    detail={
                        "code": SandboxErrorCodes.INVALID_PARAMETER,
                        "message": (
                            f"Invalid OSSFS option: contains forbidden character {char!r}. "
                            "Options must not contain shell metacharacters."
                        ),
                    },
                )

    @staticmethod
    def _validate_mount_path(path: str) -> None:
        """Validate mount path to prevent command injection in unmount operations."""
        if not path or not isinstance(path, str):
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": "Mount path cannot be empty.",
                },
            )
        if not path.startswith('/'):
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": f"Mount path must be absolute: '{path}'",
                },
            )

        dangerous_chars = [';', '&', '|', '`', '$', '(', ')', '<', '>', '\n', '\r', '\x00']
        for char in dangerous_chars:
            if char in path:
                raise HTTPException(
                    status_code=status.HTTP_400_BAD_REQUEST,
                    detail={
                        "code": SandboxErrorCodes.INVALID_PARAMETER,
                        "message": (
                            f"Invalid mount path: contains forbidden character {char!r}. "
                            "Paths must not contain shell metacharacters."
                        ),
                    },
                )

    @staticmethod
    def _validate_endpoint_url(endpoint_url: str) -> None:
        """Validate endpoint URL to prevent command injection."""
        if not endpoint_url or not isinstance(endpoint_url, str):
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": "Endpoint URL cannot be empty.",
                },
            )
        dangerous_chars = [';', '&', '|', '`', '$', '(', ')', '<', '>', '\n', '\r', ' ', '\x00']
        for char in dangerous_chars:
            if char in endpoint_url:
                raise HTTPException(
                    status_code=status.HTTP_400_BAD_REQUEST,
                    detail={
                        "code": SandboxErrorCodes.INVALID_PARAMETER,
                        "message": (
                            f"Invalid endpoint URL: contains forbidden character {char!r}. "
                            "URLs must not contain shell metacharacters or spaces."
                        ),
                    },
                )

    @staticmethod
    def _validate_ossfs_credentials(
        access_key_id: Optional[str],
        access_key_secret: Optional[str],
        version: Optional[str] = None,
    ) -> None:
        """Validate OSSFS credentials against config/passwd file injection."""
        if (
            not isinstance(access_key_id, str)
            or not isinstance(access_key_secret, str)
            or not access_key_id
            or not access_key_secret
        ):
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_OSSFS_CREDENTIALS,
                    "message": (
                        "OSSFS inline credentials are required: "
                        "accessKeyId and accessKeySecret must be provided."
                    ),
                },
            )
        forbidden = ("\n", "\r", "\x00")
        if any(ch in access_key_id or ch in access_key_secret for ch in forbidden):
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_OSSFS_CREDENTIALS,
                    "message": (
                        "OSSFS credentials must not contain newline or NUL characters."
                    ),
                },
            )
        if (version or "2.0") == "1.0" and ":" in access_key_id:
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_OSSFS_CREDENTIALS,
                    "message": "OSSFS v1.0 accessKeyId must not contain ':'.",
                },
            )

    @staticmethod
    def _normalize_ossfs_option(raw_option: str) -> str:
        option = str(raw_option).strip()
        if not option:
            return ""
        return option

    @staticmethod
    def _path_within_root(path: str, root: str) -> bool:
        """Whether a resolved path equals ``root`` or lies below it."""
        if path == root:
            return True
        try:
            return os.path.commonpath([path, root]) == root
        except ValueError:
            # Different drives on Windows, or mixed absolute and relative paths.
            return False

    def _resolve_ossfs_paths(self, volume) -> tuple[str, str]:
        """
        Resolve OSSFS base mount path and bind path.

        For OSSFS, ``volume.subPath`` represents the bucket prefix.
        The backend mount path and bind path are identical:
        - path = ossfs_mount_root/<bucket>/<subPath?>
        """
        mount_root = (self.app_config.storage.ossfs_mount_root or "").strip()
        if not mount_root.startswith("/"):
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SandboxErrorCodes.INVALID_OSSFS_MOUNT_ROOT,
                    "message": (
                        "storage.ossfs_mount_root must be configured as an absolute path."
                    ),
                },
            )

        mount_root = posixpath.normpath(mount_root)
        # The bucket name is a single path component below mount_root. Reject an
        # invalid name before joining it, so a value with separators or ".."
        # cannot escape mount_root and make callers act outside it.
        self._validate_bucket_name(volume.ossfs.bucket)
        bucket_root = posixpath.normpath(posixpath.join(mount_root, volume.ossfs.bucket))
        prefix = (volume.sub_path or "").lstrip("/")
        backend_path = posixpath.normpath(posixpath.join(bucket_root, prefix))

        bucket_prefix = bucket_root if bucket_root.endswith("/") else bucket_root + "/"
        if backend_path != bucket_root and not backend_path.startswith(bucket_prefix):
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_SUB_PATH,
                    "message": (
                        f"Volume '{volume.name}': resolved OSSFS prefix escapes bucket root."
                    ),
                },
            )

        # The checks above are lexical. Resolve symlinks already present under
        # mount_root as well, so a symlinked bucket or prefix cannot point
        # makedirs or the ossfs mount at a path outside the mount root.
        mount_real = os.path.realpath(mount_root)
        bucket_real = os.path.realpath(bucket_root)
        backend_real = os.path.realpath(backend_path)
        if not self._path_within_root(bucket_real, mount_real) or bucket_real == mount_real:
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": (
                        f"Invalid bucket name '{volume.ossfs.bucket}': resolved path leaves "
                        "storage.ossfs_mount_root."
                    ),
                },
            )
        if not self._path_within_root(backend_real, bucket_real):
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_SUB_PATH,
                    "message": (
                        f"Volume '{volume.name}': resolved OSSFS prefix leaves bucket root."
                    ),
                },
            )

        return backend_path, backend_path

    def _build_ossfs_v1_command(
        self,
        volume,
        source: str,
        backend_path: str,
        endpoint_url: str,
        passwd_file: str,
    ) -> list[str]:
        self._validate_bucket_name(volume.ossfs.bucket)
        self._validate_endpoint_url(endpoint_url)
        self._validate_mount_path(backend_path)

        cmd: list[str] = [
            "ossfs",
            source,
            backend_path,
            "-o",
            f"url={endpoint_url}",
            "-o",
            f"passwd_file={passwd_file}",
        ]
        if volume.ossfs.options:
            for raw_opt in volume.ossfs.options:
                opt = self._normalize_ossfs_option(raw_opt)
                if opt:
                    self._validate_ossfs_option(opt)
                    cmd.extend(["-o", opt])
        return cmd

    def _build_ossfs_v2_config_lines(
        self,
        volume,
        endpoint_url: str,
        prefix: str,
    ) -> list[str]:
        self._validate_bucket_name(volume.ossfs.bucket)
        self._validate_endpoint_url(endpoint_url)

        conf_lines: list[str] = [
            f"--oss_endpoint={endpoint_url}",
            f"--oss_bucket={volume.ossfs.bucket}",
            f"--oss_access_key_id={volume.ossfs.access_key_id}",
            f"--oss_access_key_secret={volume.ossfs.access_key_secret}",
        ]
        if prefix:
            normalized_prefix = prefix if prefix.endswith("/") else f"{prefix}/"
            conf_lines.append(f"--oss_bucket_prefix={normalized_prefix}")
        if volume.ossfs.options:
            for raw_opt in volume.ossfs.options:
                opt = self._normalize_ossfs_option(raw_opt)
                if opt:
                    self._validate_ossfs_option(opt)
                    conf_lines.append(f"--{opt}")
        return conf_lines

    def _build_ossfs_v2_mount_command(self, backend_path: str, conf_file: str) -> list[str]:
        self._validate_mount_path(backend_path)
        return ["ossfs2", "mount", backend_path, "-c", conf_file]

    @staticmethod
    def _write_ossfs_private_config_file(file_path: str, content: str) -> None:
        flags = os.O_WRONLY | os.O_CREAT | os.O_EXCL
        fd = os.open(file_path, flags, 0o600)
        with os.fdopen(fd, "w", encoding="utf-8") as f:
            # OSSFS requires credentials in a local config/passwd file; the file
            # is created mode 0600 with an unpredictable UUID name and removed
            # immediately after the mount command completes.
            # codeql[py/clear-text-storage-sensitive-data]
            f.write(content)

    @staticmethod
    def _run_ossfs_mount_command(cmd: list[str], volume_name: str) -> None:
        result = subprocess.run(
            cmd,
            capture_output=True,
            text=True,
            timeout=30,
            check=False,
        )
        if result.returncode != 0:
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SandboxErrorCodes.OSSFS_MOUNT_FAILED,
                    "message": (
                        f"Volume '{volume_name}': failed to mount OSSFS backend. "
                        f"stderr={result.stderr.strip() or 'unknown error'}"
                    ),
                },
            )

    def _ossfs_volume_fingerprint(self, volume: Any) -> Optional[str]:
        """Compute a digest of the OSSFS mount parameters for safe mount sharing."""
        ossfs = getattr(volume, "ossfs", None) if volume is not None else None
        if ossfs is None:
            return None
        access_key_id = getattr(ossfs, "access_key_id", None)
        access_key_secret = getattr(ossfs, "access_key_secret", None)
        endpoint = getattr(ossfs, "endpoint", None)
        bucket = getattr(ossfs, "bucket", None)
        if not (
            isinstance(access_key_id, str)
            and isinstance(access_key_secret, str)
            and isinstance(endpoint, str)
            and isinstance(bucket, str)
        ):
            return None
        version = getattr(ossfs, "version", None) or "2.0"
        sub_path = (getattr(volume, "sub_path", None) or "").strip("/")
        raw_options = getattr(ossfs, "options", None) or []
        normalized_options = sorted(
            self._normalize_ossfs_option(opt)
            for opt in raw_options
            if self._normalize_ossfs_option(opt)
        )
        payload = "\x00".join(
            [
                str(version),
                normalize_external_endpoint_url(endpoint),
                bucket,
                sub_path,
                access_key_id,
                access_key_secret,
                "\x1f".join(normalized_options),
            ]
        )
        return hashlib.sha256(payload.encode("utf-8")).hexdigest()

    def _mount_ossfs_backend_path(self, volume, backend_path: str) -> None:
        """Mount OSS bucket/path to backend_path with version-specific OSSFS arguments."""
        access_key_id = volume.ossfs.access_key_id
        access_key_secret = volume.ossfs.access_key_secret
        version = volume.ossfs.version or "2.0"
        self._validate_ossfs_credentials(access_key_id, access_key_secret, version)

        bucket = volume.ossfs.bucket
        prefix = (volume.sub_path or "").strip("/")
        source = f"{bucket}:/{prefix}" if prefix else bucket
        endpoint = volume.ossfs.endpoint
        endpoint_url = normalize_external_endpoint_url(endpoint)

        passwd_file: Optional[str] = None
        conf_file: Optional[str] = None
        try:
            if version == "1.0":
                passwd_file = os.path.join(
                    tempfile.gettempdir(),
                    f"opensandbox-ossfs-inline-{uuid4().hex}",
                )
                self._write_ossfs_private_config_file(
                    passwd_file,
                    f"{bucket}:{access_key_id}:{access_key_secret}",
                )
                cmd = self._build_ossfs_v1_command(
                    volume=volume,
                    source=source,
                    backend_path=backend_path,
                    endpoint_url=endpoint_url,
                    passwd_file=passwd_file,
                )
            elif version == "2.0":
                conf_lines = self._build_ossfs_v2_config_lines(
                    volume=volume,
                    endpoint_url=endpoint_url,
                    prefix=prefix,
                )
                conf_file = os.path.join(
                    tempfile.gettempdir(),
                    f"opensandbox-ossfs2-{uuid4().hex}.conf",
                )
                self._write_ossfs_private_config_file(conf_file, "\n".join(conf_lines) + "\n")
                cmd = self._build_ossfs_v2_mount_command(backend_path, conf_file)
            else:
                raise HTTPException(
                    status_code=status.HTTP_400_BAD_REQUEST,
                    detail={
                        "code": SandboxErrorCodes.INVALID_OSSFS_VERSION,
                        "message": (
                            f"Volume '{volume.name}': unsupported OSSFS version '{version}'."
                        ),
                    },
                )
            # Create the mount point only after the command and config have been
            # validated, so a rejected request leaves no host directories behind.
            os.makedirs(backend_path, exist_ok=True)
            self._run_ossfs_mount_command(cmd, volume.name)
        except subprocess.TimeoutExpired as exc:
            self._detach_timed_out_mount(backend_path)
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SandboxErrorCodes.OSSFS_MOUNT_FAILED,
                    "message": (
                        f"Volume '{volume.name}': ossfs mount command timed out "
                        f"after {exc.timeout}s"
                    ),
                },
            ) from exc
        except OSError as exc:
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail={
                    "code": SandboxErrorCodes.OSSFS_MOUNT_FAILED,
                    "message": (
                        f"Volume '{volume.name}': failed to execute ossfs command: {exc}"
                    ),
                },
            ) from exc
        finally:
            if passwd_file:
                try:
                    os.remove(passwd_file)
                except OSError:
                    pass
            if conf_file:
                try:
                    os.remove(conf_file)
                except OSError:
                    pass

    @contextmanager
    def _ossfs_path_lock(self, mount_key: str) -> Iterator[None]:
        """Serialize mounting and unmounting one OSSFS path.

        Other paths are not blocked by a slow mount or unmount; the shared
        _ossfs_mount_lock only guards the ref counts and this lock table.
        """
        with self._ossfs_mount_lock:
            lock = self._ossfs_path_locks.get(mount_key)
            if lock is None:
                lock = Lock()
                self._ossfs_path_locks[mount_key] = lock
        # Active and waiting calls retain the lock; idle entries disappear.
        with lock:
            yield

    def _ensure_ossfs_mounted(self, volume_or_mount_key) -> str:
        """Ensure OSSFS backend path is mounted and return mount key."""
        if isinstance(volume_or_mount_key, str):
            mount_key = volume_or_mount_key
            backend_path = volume_or_mount_key
            volume = None
        else:
            volume = volume_or_mount_key
            backend_path, _ = self._resolve_ossfs_paths(volume)
            mount_key = backend_path

        fingerprint = self._ossfs_volume_fingerprint(volume)
        fingerprints: Optional[dict[str, str]] = getattr(
            self, "_ossfs_mount_fingerprints", None
        )
        if fingerprints is None:
            fingerprints = {}
            self._ossfs_mount_fingerprints = fingerprints

        with self._ossfs_path_lock(mount_key):
            with self._ossfs_mount_lock:
                current = self._ossfs_mount_ref_counts.get(mount_key, 0)
                if current > 0:
                    existing_fp = fingerprints.get(mount_key)
                    if (
                        fingerprint is not None
                        and existing_fp is not None
                        and not hmac.compare_digest(existing_fp, fingerprint)
                    ):
                        vol_name = getattr(volume, "name", mount_key)
                        raise HTTPException(
                            status_code=status.HTTP_409_CONFLICT,
                            detail={
                                "code": SandboxErrorCodes.OSSFS_MOUNT_FAILED,
                                "message": (
                                    f"Volume '{vol_name}': OSSFS path '{mount_key}' is "
                                    "already mounted with different credentials or options."
                                ),
                            },
                        )
                    self._ossfs_mount_ref_counts[mount_key] = current + 1
                    return mount_key

            if not os.path.ismount(backend_path):
                if volume is None:
                    raise HTTPException(
                        status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                        detail={
                            "code": SandboxErrorCodes.OSSFS_MOUNT_FAILED,
                            "message": (
                                f"Failed to mount OSSFS path '{mount_key}': "
                                "missing volume context."
                            ),
                        },
                    )
                self._mount_ossfs_backend_path(volume, backend_path)

            with self._ossfs_mount_lock:
                self._ossfs_mount_ref_counts[mount_key] = 1
                if fingerprint is not None:
                    fingerprints[mount_key] = fingerprint
            return mount_key

    def _release_ossfs_mount(self, mount_key: str) -> None:
        """Release one reference and unmount when ref count reaches zero.

        The unmount runs under the path lock, like the mount in
        _ensure_ossfs_mounted, so a concurrent create of the same path waits
        for it and mounts again instead of reusing a path that is being
        unmounted.
        """
        self._validate_mount_path(mount_key)

        with self._ossfs_path_lock(mount_key):
            with self._ossfs_mount_lock:
                current = self._ossfs_mount_ref_counts.get(mount_key, 0)
                if current <= 0:
                    logger.warning(
                        f"Skipping OSSFS unmount for untracked mount key '{mount_key}'."
                    )
                    return
                if current > 1:
                    self._ossfs_mount_ref_counts[mount_key] = current - 1
                    return

            if os.path.ismount(mount_key):
                self._unmount_ossfs_path(mount_key)

            with self._ossfs_mount_lock:
                self._ossfs_mount_ref_counts.pop(mount_key, None)
                fingerprints = getattr(self, "_ossfs_mount_fingerprints", None)
                if fingerprints is not None:
                    fingerprints.pop(mount_key, None)

    @staticmethod
    def _unmount_ossfs_path(mount_key: str) -> None:
        errors: list[str] = []
        for cmd in (["fusermount", "-u", mount_key], ["umount", mount_key]):
            try:
                result = subprocess.run(
                    cmd,
                    capture_output=True,
                    text=True,
                    timeout=20,
                    check=False,
                )
            except subprocess.TimeoutExpired as exc:
                # run() killed and reaped the helper, but it may already have detached the mount.
                if not os.path.ismount(mount_key):
                    return
                errors.append(f"{cmd[0]} timed out after {exc.timeout}s")
                continue
            except OSError as exc:
                errors.append(f"{cmd[0]}: {exc}")
                continue
            if result.returncode == 0:
                return
            errors.append(result.stderr.strip() or "unknown error")

        raise HTTPException(
            status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
            detail={
                "code": SandboxErrorCodes.OSSFS_UNMOUNT_FAILED,
                "message": f"Failed to unmount OSSFS path '{mount_key}': {'; '.join(errors)}",
            },
        )

    def _detach_timed_out_mount(self, backend_path: str) -> None:
        """Detach a mount left behind by a mount helper killed on timeout.

        The path has no reference yet, so nothing else would unmount it, and the
        next create would reuse it even with different credentials.
        """
        # A FUSE mount whose process is gone cannot be stat'ed: lexists() and
        # ismount() are both False, but the mount still blocks later creates.
        if os.path.lexists(backend_path) and not os.path.ismount(backend_path):
            return
        try:
            self._unmount_ossfs_path(backend_path)
        except HTTPException as exc:
            logger.warning(
                f"Failed to detach OSSFS mount {backend_path} after mount timeout: {exc.detail}"
            )

    def _release_ossfs_mounts(self, mount_keys: list[str]) -> None:
        for key in mount_keys:
            try:
                self._release_ossfs_mount(key)
            except HTTPException as exc:
                logger.warning(f"Failed to release OSSFS mount {key}: {exc.detail}")

    def _prepare_ossfs_mounts(self, volumes: Optional[list]) -> list[str]:
        if not volumes:
            return []
        key_to_volume: dict[str, Any] = {}
        prepared_mount_keys: list[str] = []
        for volume in volumes:
            if volume.ossfs is not None:
                mount_key, _ = self._resolve_ossfs_paths(volume)
                if mount_key not in key_to_volume:
                    key_to_volume[mount_key] = volume
        try:
            for mount_key, volume in key_to_volume.items():
                self._ensure_ossfs_mounted(volume)
                prepared_mount_keys.append(mount_key)
            return list(key_to_volume.keys())
        except Exception:
            # Roll back mounts already prepared in this batch.
            self._release_ossfs_mounts(prepared_mount_keys)
            raise

    def _validate_ossfs_volume(self, volume) -> None:
        """Docker-specific validation for OSSFS backend."""
        if os.name == "nt":
            raise HTTPException(
                status_code=status.HTTP_400_BAD_REQUEST,
                detail={
                    "code": SandboxErrorCodes.INVALID_PARAMETER,
                    "message": (
                        "OSSFS backend on Docker runtime requires a Linux host with FUSE support. "
                        "Running OpenSandbox Server on Windows is not supported for OSSFS mounts."
                    ),
                },
            )

        self._validate_ossfs_credentials(
            volume.ossfs.access_key_id,
            volume.ossfs.access_key_secret,
            volume.ossfs.version,
        )

        self._resolve_ossfs_paths(volume)
