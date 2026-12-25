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

from opensandbox_server.config import AppConfig, RuntimeConfig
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
