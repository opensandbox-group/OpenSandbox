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

import json
import os
import stat
import subprocess
from unittest.mock import MagicMock, patch

import pytest
from fastapi import HTTPException

from opensandbox_server.api.schema import OSSFS, Volume
from opensandbox_server.config import AppConfig, RuntimeConfig, StorageConfig
from opensandbox_server.services.constants import (
    SANDBOX_EXPIRES_AT_LABEL,
    SANDBOX_ID_LABEL,
    SANDBOX_MANAGED_VOLUMES_LABEL,
    SANDBOX_OSSFS_MOUNTS_LABEL,
    SandboxErrorCodes,
)
from opensandbox_server.services.docker import DockerSandboxService
from opensandbox_server.services.docker.metadata import DockerMetadataStore
from opensandbox_server.services.docker.ossfs_mixin import OSSFSMixin


def _docker_config(ossfs_mount_root: str) -> AppConfig:
    return AppConfig(
        runtime=RuntimeConfig(type="docker", execd_image="execd:test"),
        storage=StorageConfig(ossfs_mount_root=ossfs_mount_root),
    )


def _ossfs_volume(bucket: str, sub_path: str | None = None, version: str = "2.0") -> Volume:
    return Volume(
        name="oss-data",
        ossfs=OSSFS(
            bucket=bucket,
            endpoint="oss-cn-hangzhou.aliyuncs.com",
            version=version,
            access_key_id="AKIDEXAMPLE",
            access_key_secret="SECRETEXAMPLE",
        ),
        mount_path="/mnt/data",
        sub_path=sub_path,
    )


@pytest.mark.parametrize("bucket", ["abc", "my-bucket-01", "a" * 63])
def test_validate_bucket_name_accepts_valid_names(bucket) -> None:
    OSSFSMixin._validate_bucket_name(bucket)


@pytest.mark.parametrize("whitespace", ["\n", "\r\n", "\t", " "])
def test_validate_bucket_name_rejects_trailing_whitespace(whitespace) -> None:
    with pytest.raises(HTTPException) as exc_info:
        OSSFSMixin._validate_bucket_name("my-bucket" + whitespace)
    assert exc_info.value.status_code == 400
    assert exc_info.value.detail["code"] == SandboxErrorCodes.INVALID_PARAMETER


@pytest.mark.parametrize("bucket", ["my bucket", "my-bucket\nx", "My-Bucket"])
def test_validate_bucket_name_rejects_invalid_characters(bucket) -> None:
    with pytest.raises(HTTPException) as exc_info:
        OSSFSMixin._validate_bucket_name(bucket)
    assert exc_info.value.status_code == 400


@pytest.mark.parametrize("bucket", ["a", "ab", "a" * 64])
def test_validate_bucket_name_rejects_names_outside_3_to_63_chars(bucket) -> None:
    with pytest.raises(HTTPException) as exc_info:
        OSSFSMixin._validate_bucket_name(bucket)
    assert exc_info.value.status_code == 400
    assert exc_info.value.detail["code"] == SandboxErrorCodes.INVALID_PARAMETER


@pytest.mark.parametrize(
    "bucket",
    ["../escape", "../../tmp/evil", "a/b", "/etc", "..x", "x/.."],
)
def test_resolve_ossfs_paths_rejects_bucket_outside_mount_root(bucket) -> None:
    config = _docker_config("/mnt/ossfs")
    with patch("docker.from_env"):
        service = DockerSandboxService(config=config)
        with pytest.raises(HTTPException) as exc_info:
            service._resolve_ossfs_paths(_ossfs_volume(bucket))

    assert exc_info.value.status_code == 400
    assert exc_info.value.detail["code"] == SandboxErrorCodes.INVALID_PARAMETER


@pytest.mark.parametrize("bucket", ["../escape", "abc/.."])
def test_resolve_ossfs_paths_containment_rejects_bucket_outside_mount_root(
    monkeypatch, bucket
) -> None:
    config = _docker_config("/mnt/ossfs")
    with patch("docker.from_env"):
        service = DockerSandboxService(config=config)
        # Bypass the name check to exercise the resolved-path containment guard.
        monkeypatch.setattr(service, "_validate_bucket_name", lambda name: None)
        with pytest.raises(HTTPException) as exc_info:
            service._resolve_ossfs_paths(_ossfs_volume(bucket))

    assert exc_info.value.status_code == 400
    assert exc_info.value.detail["code"] == SandboxErrorCodes.INVALID_PARAMETER
    assert "leaves storage.ossfs_mount_root" in exc_info.value.detail["message"]


@pytest.mark.parametrize(
    ("mount_root", "expected_bucket_root"),
    [
        ("/mnt/ossfs", "/mnt/ossfs/my-bucket"),
        ("/mnt/ossfs/", "/mnt/ossfs/my-bucket"),
        ("/", "/my-bucket"),
    ],
)
def test_resolve_ossfs_paths_builds_bucket_and_prefix_under_mount_root(
    mount_root, expected_bucket_root
) -> None:
    config = _docker_config(mount_root)
    with patch("docker.from_env"):
        service = DockerSandboxService(config=config)

        expected = f"{expected_bucket_root}/task-001"
        assert service._resolve_ossfs_paths(_ossfs_volume("my-bucket", "task-001")) == (
            expected,
            expected,
        )


# Docker OSSFS mounts require a Linux host, so tmp_path-based cases below run
# only where the mount root can be a POSIX path.
_posix_host_only = pytest.mark.skipif(
    os.name == "nt", reason="Docker OSSFS mounts require a Linux host."
)


@_posix_host_only
def test_resolve_ossfs_paths_rejects_symlinked_bucket_outside_mount_root(tmp_path) -> None:
    mount_root = tmp_path / "ossfs"
    mount_root.mkdir()
    outside = tmp_path / "outside"
    outside.mkdir()
    (mount_root / "linked-bucket").symlink_to(outside, target_is_directory=True)
    config = _docker_config(str(mount_root))
    with patch("docker.from_env"):
        service = DockerSandboxService(config=config)
        with pytest.raises(HTTPException) as exc_info:
            service._resolve_ossfs_paths(_ossfs_volume("linked-bucket"))

    assert exc_info.value.status_code == 400
    assert exc_info.value.detail["code"] == SandboxErrorCodes.INVALID_PARAMETER


@_posix_host_only
def test_resolve_ossfs_paths_rejects_symlinked_prefix_outside_bucket(tmp_path) -> None:
    bucket_dir = tmp_path / "ossfs" / "my-bucket"
    bucket_dir.mkdir(parents=True)
    outside = tmp_path / "outside"
    outside.mkdir()
    (bucket_dir / "linked-prefix").symlink_to(outside, target_is_directory=True)
    config = _docker_config(str(tmp_path / "ossfs"))
    with patch("docker.from_env"):
        service = DockerSandboxService(config=config)
        with pytest.raises(HTTPException) as exc_info:
            service._resolve_ossfs_paths(_ossfs_volume("my-bucket", "linked-prefix"))

    assert exc_info.value.status_code == 400
    assert exc_info.value.detail["code"] == SandboxErrorCodes.INVALID_SUB_PATH


@_posix_host_only
def test_prepare_ossfs_mounts_rejects_traversal_bucket_without_creating_directories(
    tmp_path,
) -> None:
    config = _docker_config(str(tmp_path / "ossfs"))
    with patch("docker.from_env"):
        service = DockerSandboxService(config=config)
        with pytest.raises(HTTPException) as exc_info:
            service._prepare_ossfs_mounts([_ossfs_volume("../escape")])

    assert exc_info.value.status_code == 400
    assert exc_info.value.detail["code"] == SandboxErrorCodes.INVALID_PARAMETER
    assert not (tmp_path / "escape").exists()
    assert not (tmp_path / "ossfs").exists()


@_posix_host_only
def test_mount_ossfs_backend_path_rejects_invalid_bucket_before_creating_directory(
    tmp_path,
) -> None:
    backend_path = tmp_path / "ossfs" / "escape"
    config = _docker_config(str(tmp_path / "ossfs"))
    with patch("docker.from_env"):
        service = DockerSandboxService(config=config)
        with patch("opensandbox_server.services.docker.ossfs_mixin.subprocess.run") as mock_run:
            with pytest.raises(HTTPException) as exc_info:
                service._mount_ossfs_backend_path(
                    _ossfs_volume("../escape"),
                    str(backend_path),
                )

    assert exc_info.value.status_code == 400
    assert exc_info.value.detail["code"] == SandboxErrorCodes.INVALID_PARAMETER
    assert not backend_path.exists()
    mock_run.assert_not_called()


@_posix_host_only
def test_mount_ossfs_backend_path_reports_makedirs_failure(tmp_path) -> None:
    backend_path = tmp_path / "ossfs" / "my-bucket"
    backend_path.parent.mkdir()
    backend_path.write_text("not a directory", encoding="utf-8")
    conf_dir = tmp_path / "confs"
    conf_dir.mkdir()
    config = _docker_config(str(tmp_path / "ossfs"))
    with patch("docker.from_env"):
        service = DockerSandboxService(config=config)
        with patch(
            "opensandbox_server.services.docker.ossfs_mixin.tempfile.gettempdir",
            return_value=str(conf_dir),
        ):
            with pytest.raises(HTTPException) as exc_info:
                service._mount_ossfs_backend_path(
                    _ossfs_volume("my-bucket"),
                    str(backend_path),
                )

    assert exc_info.value.status_code == 500
    assert exc_info.value.detail["code"] == SandboxErrorCodes.OSSFS_MOUNT_FAILED
    assert list(conf_dir.iterdir()) == []


@_posix_host_only
@pytest.mark.parametrize("version", ["1.0", "2.0"])
def test_mount_ossfs_backend_path_maps_makedirs_permission_error(tmp_path, version) -> None:
    backend_path = tmp_path / "ossfs" / "my-bucket"
    conf_dir = tmp_path / "confs"
    conf_dir.mkdir()
    config = _docker_config(str(tmp_path / "ossfs"))
    with patch("docker.from_env"):
        service = DockerSandboxService(config=config)
        with (
            patch(
                "opensandbox_server.services.docker.ossfs_mixin.tempfile.gettempdir",
                return_value=str(conf_dir),
            ),
            patch(
                "opensandbox_server.services.docker.ossfs_mixin.os.makedirs",
                side_effect=PermissionError("permission denied"),
            ),
            patch("opensandbox_server.services.docker.ossfs_mixin.subprocess.run") as mock_run,
        ):
            with pytest.raises(HTTPException) as exc_info:
                service._mount_ossfs_backend_path(
                    _ossfs_volume("my-bucket", version=version),
                    str(backend_path),
                )

    assert exc_info.value.status_code == 500
    assert exc_info.value.detail["code"] == SandboxErrorCodes.OSSFS_MOUNT_FAILED
    assert not backend_path.exists()
    assert list(conf_dir.iterdir()) == []
    mock_run.assert_not_called()


@_posix_host_only
def test_mount_timeout_does_not_leave_mount_for_next_create(tmp_path) -> None:
    mounted: set[str] = set()
    commands: list[str] = []

    def run(cmd: list[str], **kwargs):
        commands.append(cmd[0])
        if cmd[0] == "ossfs2":
            mounted.add(cmd[2])
            if commands.count("ossfs2") == 1:
                raise subprocess.TimeoutExpired(cmd, kwargs["timeout"])
        else:
            mounted.discard(cmd[-1])
        return subprocess.CompletedProcess(cmd, 0)

    first, second = _ossfs_volume("my-bucket"), _ossfs_volume("my-bucket")
    assert second.ossfs is not None
    second.ossfs.access_key_secret = "OTHERSECRET"
    conf_dir = tmp_path / "confs"
    conf_dir.mkdir()
    with (
        patch("docker.from_env"),
        patch(
            "opensandbox_server.services.docker.ossfs_mixin.tempfile.gettempdir",
            return_value=str(conf_dir),
        ),
        patch("os.path.ismount", side_effect=lambda path: path in mounted),
        patch("subprocess.run", side_effect=run),
    ):
        service = DockerSandboxService(config=_docker_config(str(tmp_path / "ossfs")))
        with pytest.raises(HTTPException) as exc_info:
            service._prepare_ossfs_mounts([first])

        assert exc_info.value.status_code == 500
        assert exc_info.value.detail["code"] == SandboxErrorCodes.OSSFS_MOUNT_FAILED
        assert "timed out" in exc_info.value.detail["message"]
        assert mounted == set()
        assert service._ossfs_mount_ref_counts == {}
        assert list(conf_dir.iterdir()) == []

        service._prepare_ossfs_mounts([second])

    # The second create mounts with its own credentials instead of reusing the first mount.
    assert commands == ["ossfs2", "fusermount", "ossfs2"]


@_posix_host_only
@pytest.mark.parametrize(
    ("reachable", "unmount_commands"),
    [(True, []), (False, ["fusermount", "umount"])],
    ids=["never-mounted", "dead-fuse-mount"],
)
def test_mount_timeout_unmounts_only_when_needed(tmp_path, reachable, unmount_commands) -> None:
    def run(cmd: list[str], **kwargs):
        if cmd[0] == "ossfs2":
            raise subprocess.TimeoutExpired(cmd, kwargs["timeout"])
        return subprocess.CompletedProcess(cmd, 1, stderr="busy")

    with (
        patch("docker.from_env"),
        # ismount() is also False for a FUSE mount whose process is gone.
        patch("os.path.ismount", return_value=False),
        patch("os.path.lexists", return_value=reachable),
        patch("subprocess.run", side_effect=run) as mock_run,
    ):
        service = DockerSandboxService(config=_docker_config(str(tmp_path / "ossfs")))
        with pytest.raises(HTTPException) as exc_info:
            service._prepare_ossfs_mounts([_ossfs_volume("my-bucket")])

    # A failed cleanup must not replace the mount error.
    assert exc_info.value.detail["code"] == SandboxErrorCodes.OSSFS_MOUNT_FAILED
    assert [c.args[0][0] for c in mock_run.call_args_list] == ["ossfs2", *unmount_commands]


def test_write_ossfs_private_config_file_writes_content(tmp_path) -> None:
    config_path = tmp_path / "ossfs.conf"

    OSSFSMixin._write_ossfs_private_config_file(str(config_path), "secret")

    assert config_path.read_text(encoding="utf-8") == "secret"


@pytest.mark.skipif(os.name == "nt", reason="Windows does not expose POSIX owner-only mode bits.")
def test_write_ossfs_private_config_file_uses_owner_only_mode(tmp_path) -> None:
    config_path = tmp_path / "ossfs.conf"

    OSSFSMixin._write_ossfs_private_config_file(str(config_path), "secret")

    assert stat.S_IMODE(config_path.stat().st_mode) == 0o600


@pytest.mark.parametrize(
    "failure",
    [
        FileNotFoundError("fusermount"),
        PermissionError("permission denied"),
        subprocess.TimeoutExpired("fusermount", 20),
        subprocess.CompletedProcess([], 1, stderr="busy"),
    ],
    ids=["missing", "permission-denied", "timeout", "nonzero"],
)
def test_unmount_falls_back_to_umount(failure) -> None:
    path = "/mnt/ossfs/bucket/data"
    with (
        patch("os.path.ismount", return_value=True),
        patch("subprocess.run", side_effect=[failure, subprocess.CompletedProcess([], 0)]) as run,
    ):
        OSSFSMixin._unmount_ossfs_path(path)

    assert [c.args[0] for c in run.call_args_list] == [["fusermount", "-u", path], ["umount", path]]


def test_unmount_skips_fallback_if_timeout_left_path_unmounted() -> None:
    path = "/mnt/ossfs/bucket/data"
    with (
        patch("os.path.ismount", return_value=False) as mounted,
        patch("subprocess.run", side_effect=subprocess.TimeoutExpired("fusermount", 20)) as run,
    ):
        OSSFSMixin._unmount_ossfs_path(path)

    mounted.assert_called_once_with(path)
    assert [c.args[0] for c in run.call_args_list] == [["fusermount", "-u", path]]


@pytest.mark.parametrize(
    "failure",
    [FileNotFoundError("umount"), subprocess.TimeoutExpired("umount", 20)],
    ids=["missing", "timeout"],
)
def test_unmount_reports_both_failures(failure) -> None:
    busy = subprocess.CompletedProcess([], 1, stderr="busy")
    with (
        patch("os.path.ismount", return_value=True),
        patch("subprocess.run", side_effect=[busy, failure]),
        pytest.raises(HTTPException) as exc_info,
    ):
        OSSFSMixin._unmount_ossfs_path("/mnt/ossfs/bucket/data")

    assert exc_info.value.status_code == 500
    assert exc_info.value.detail["code"] == SandboxErrorCodes.OSSFS_UNMOUNT_FAILED
    assert "busy" in exc_info.value.detail["message"]
    assert "umount" in exc_info.value.detail["message"]


def test_failed_unmount_does_not_abort_expired_sandbox_cleanup_on_restart() -> None:
    config = AppConfig(runtime=RuntimeConfig(type="docker", execd_image="execd:test"))
    first, second = "/mnt/ossfs/bucket/first", "/mnt/ossfs/bucket/second"
    labels = {
        SANDBOX_ID_LABEL: "expired",
        SANDBOX_EXPIRES_AT_LABEL: "2020-01-01T00:00:00Z",
        SANDBOX_OSSFS_MOUNTS_LABEL: json.dumps([first, second]),
        SANDBOX_MANAGED_VOLUMES_LABEL: json.dumps(["data"]),
    }
    results = [
        FileNotFoundError("fusermount"),
        subprocess.TimeoutExpired("umount", 20),
        subprocess.CompletedProcess([], 0),
        subprocess.CompletedProcess([], 0),
    ]
    with (
        patch("docker.from_env") as docker,
        patch.object(DockerSandboxService, "_cleanup_egress_sidecar"),
        patch.object(DockerSandboxService, "_cleanup_windows_oem_volume") as cleanup_oem,
        patch.object(DockerSandboxService, "_cleanup_managed_volumes") as cleanup,
        patch.object(DockerMetadataStore, "get_expiration", return_value=None),
        patch.object(DockerMetadataStore, "delete") as delete,
        patch("os.path.ismount", return_value=True),
        patch("subprocess.run", side_effect=results) as run,
    ):
        containers = docker.return_value.containers
        containers.list.return_value = [MagicMock(id="main", attrs={"Labels": labels})]
        main = containers.get.return_value
        main.attrs = {"Config": {"Labels": labels}, "State": {"Running": False}}

        service = DockerSandboxService(config=config)

        # Only the failed mount should remain tracked for a later release.
        assert service._ossfs_mount_ref_counts == {first: 1}
        service._release_ossfs_mount(first)

    main.remove.assert_called_once_with(force=True)
    assert [c.args[0] for c in run.call_args_list] == [
        ["fusermount", "-u", first],
        ["umount", first],
        ["fusermount", "-u", second],
        ["fusermount", "-u", first],
    ]
    assert service._ossfs_mount_ref_counts == {}
    cleanup_oem.assert_called_once_with("expired", labels)
    cleanup.assert_called_once_with("expired", ["data"])
    delete.assert_called_once_with("expired")
