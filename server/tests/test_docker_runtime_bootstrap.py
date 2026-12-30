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

import io
import pathlib
import tarfile
from unittest.mock import MagicMock, patch

from docker.errors import DockerException, NotFound as DockerNotFound
from fastapi import HTTPException
import pytest

from opensandbox_server.config import AppConfig, IngressConfig, RuntimeConfig, ServerConfig
from opensandbox_server.services.constants import SandboxErrorCodes
from opensandbox_server.services.docker import DockerSandboxService
from opensandbox_server.services.docker.metadata import DockerMetadataStore
from opensandbox_server.services.docker.runtime import (
    ENV_FILE_PATH,
    OPENSANDBOX_DIR,
    PASSWD_MAX_BYTES,
)


@pytest.fixture(autouse=True)
def _isolate_docker_metadata_store(tmp_path: pathlib.Path, monkeypatch: pytest.MonkeyPatch):
    monkeypatch.setattr(
        "opensandbox_server.services.docker.docker_service.DockerMetadataStore",
        lambda root=None: DockerMetadataStore(root=root or (tmp_path / "metadata")),
    )


def _app_config() -> AppConfig:
    return AppConfig(
        server=ServerConfig(),
        runtime=RuntimeConfig(type="docker", execd_image="ghcr.io/opensandbox/platform:latest"),
        ingress=IngressConfig(mode="direct"),
    )


def _extract_bootstrap_script(archive_bytes: bytes) -> str:
    with tarfile.open(fileobj=io.BytesIO(archive_bytes), mode="r:") as tar:
        member = tar.getmember("bootstrap.sh")
        extracted = tar.extractfile(member)
        assert extracted is not None
        return extracted.read().decode("utf-8")


def _read_full_bootstrap_sh() -> bytes:
    """Read the real execd bootstrap.sh from the components directory."""
    repo_root = pathlib.Path(__file__).resolve().parents[2]
    bs_path = repo_root / "components" / "execd" / "bootstrap.sh"
    script_bytes = bs_path.read_bytes()

    # Wrap as a tar archive so it can be consumed by _install_bootstrap_script
    # via put_archive, just like Docker's get_archive returns.
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w") as tar:
        info = tarfile.TarInfo(name="bootstrap.sh")
        info.mode = 0o755
        info.size = len(script_bytes)
        tar.addfile(info, io.BytesIO(script_bytes))
    return buf.getvalue()


@patch("opensandbox_server.services.docker.docker_service.docker")
def test_install_bootstrap_script_uses_full_bootstrap_sh(mock_docker):
    """Verify _install_bootstrap_script writes the full bootstrap.sh from the cache.

    The test pre-populates _bootstrap_script_cache with the real bootstrap.sh
    from components/execd/bootstrap.sh and asserts that the installed content
    contains features from the full script (MITM CA handling, signal forwarding,
    etc.) that were absent from the old inline-generated shim.
    """
    mock_docker.from_env.return_value = MagicMock()
    service = DockerSandboxService(config=_app_config())

    # Pre-populate the cache as _copy_execd_to_container would.
    cache_key = service._normalize_platform_key(None)
    archive = _read_full_bootstrap_sh()
    service._bootstrap_script_cache[cache_key] = archive

    mock_container = MagicMock()

    with patch.object(service, "_ensure_directory") as mock_ensure_dir, patch.object(
        service, "_docker_operation"
    ):
        service._install_bootstrap_script(mock_container, "test-sandbox")

    mock_ensure_dir.assert_called_once()
    archive_bytes = mock_container.put_archive.call_args.kwargs["data"]
    script = _extract_bootstrap_script(archive_bytes)

    assert "trust_mitm_ca" in script
    assert "trust_mitm_ca_jdk" in script
    assert "_forward_signal" in script
    assert "OPENSANDBOX_MERGED_CA" in script
    assert "EXECD_BOOTSTRAP_PRE_SCRIPT" in script

    assert 'EXECD="${EXECD:=/opt/opensandbox/execd}"' in script or "EXECD=" in script
    assert 'if [ -z "${EXECD_ENVS:-}" ]; then' in script
    assert 'export EXECD_ENVS' in script


@patch("opensandbox_server.services.docker.docker_service.docker")
def test_copy_session_gate_installs_cached_archive_in_managed_directory(mock_docker):
    mock_docker.from_env.return_value = MagicMock()
    service = DockerSandboxService(config=_app_config())
    cache_key = service._normalize_platform_key(None)
    service._session_gate_archive_cache[cache_key] = b"session-gate-archive"
    mock_container = MagicMock()

    with patch.object(service, "_docker_operation"):
        service._copy_session_gate_to_container(mock_container, "test-sandbox")

    mock_container.put_archive.assert_called_once_with(
        path=OPENSANDBOX_DIR,
        data=b"session-gate-archive",
    )


@patch("opensandbox_server.services.docker.docker_service.docker")
def test_copy_session_gate_is_backward_compatible_when_archive_is_missing(mock_docker):
    mock_docker.from_env.return_value = MagicMock()
    service = DockerSandboxService(config=_app_config())
    mock_container = MagicMock()

    service._copy_session_gate_to_container(mock_container, "test-sandbox")

    mock_container.put_archive.assert_not_called()


@patch("opensandbox_server.services.docker.docker_service.docker")
def test_copy_session_gate_rejects_distribution_failure(mock_docker):
    mock_docker.from_env.return_value = MagicMock()
    service = DockerSandboxService(config=_app_config())
    cache_key = service._normalize_platform_key(None)
    service._session_gate_archive_cache[cache_key] = b"session-gate-archive"
    mock_container = MagicMock()
    mock_container.put_archive.side_effect = DockerException("copy failed")

    with patch.object(service, "_docker_operation"):
        with pytest.raises(HTTPException) as exc_info:
            service._copy_session_gate_to_container(mock_container, "test-sandbox")

    assert exc_info.value.status_code == 500
    assert exc_info.value.detail["code"] == SandboxErrorCodes.EXECD_DISTRIBUTION_FAILED


@patch("opensandbox_server.services.docker.docker_service.docker")
def test_prepare_sandbox_runtime_distributes_session_gate(mock_docker):
    mock_docker.from_env.return_value = MagicMock()
    service = DockerSandboxService(config=_app_config())
    mock_container = MagicMock()

    with patch.object(service, "_copy_execd_to_container"), patch.object(
        service,
        "_install_bootstrap_script",
    ), patch.object(service, "_copy_bwrap_to_container"), patch.object(
        service,
        "_copy_session_gate_to_container",
    ) as copy_gate:
        service._prepare_sandbox_runtime(mock_container, "test-sandbox")

    copy_gate.assert_called_once_with(mock_container, "test-sandbox", None)


PASSWD = b"""\
root:x:0:0:root:/root:/bin/sh
toor:x:0:0::/root:/bin/sh
short
app:x:1000:1000::/home/app:/bin/sh
"""


def _container_with_files(image_user: str, files: dict[str, bytes | str]) -> MagicMock:
    """Return a container whose files are given by path; a string is a link to that path."""

    def get_archive(path):
        if path not in files:
            raise DockerNotFound("no such file")
        content = files[path]
        info = tarfile.TarInfo(name=pathlib.PurePosixPath(path).name)
        if isinstance(content, str):
            info.type, info.linkname = tarfile.SYMTYPE, content
            link_target, content = content, b""
        else:
            link_target = ""
        info.size = len(content)
        buf = io.BytesIO()
        with tarfile.open(fileobj=buf, mode="w") as tar:
            tar.addfile(info, io.BytesIO(content))
        return iter([buf.getvalue()]), {"linkTarget": link_target}

    container = MagicMock(attrs={"Config": {"User": image_user}})
    container.get_archive.side_effect = get_archive
    return container


@pytest.mark.parametrize(
    ("image_user", "files", "expected_uid"),
    [
        ("", {}, None),
        ("root", {}, None),
        ("0:0", {}, None),
        ("toor", {"/etc/passwd": PASSWD}, None),
        ("app", {"/etc/passwd": PASSWD}, 1000),
        ("app:app", {"/etc/passwd": PASSWD}, 1000),
        ("app", {"/etc/passwd": "/nix/passwd", "/nix/passwd": PASSWD}, 1000),
        ("12345:0", {}, 12345),
        ("app", {"/etc/passwd": PASSWD, ENV_FILE_PATH: b"A=1\n"}, None),
    ],
)
@patch("opensandbox_server.services.docker.docker_service.docker")
def test_prepare_sandbox_runtime_creates_missing_env_file_for_non_root_images(
    mock_docker, image_user, files, expected_uid
):
    mock_docker.from_env.return_value = MagicMock()
    service = DockerSandboxService(config=_app_config())
    mock_container = _container_with_files(image_user, files)

    with patch.object(service, "_docker_operation"), patch.object(
        service, "_copy_execd_to_container"
    ), patch.object(service, "_install_bootstrap_script"):
        service._prepare_sandbox_runtime(mock_container, "test-sandbox")

    created = [
        (call.kwargs["path"], member.name, member.uid, member.mode)
        for call in mock_container.put_archive.call_args_list
        for member in tarfile.open(fileobj=io.BytesIO(call.kwargs["data"])).getmembers()
    ]
    expected = [] if expected_uid is None else [(OPENSANDBOX_DIR, ".env", expected_uid, 0o644)]
    assert created == expected


@pytest.mark.parametrize(
    ("files", "expect_attempt"),
    [
        ({"/etc/passwd": PASSWD}, True),
        ({}, False),
        ({"/etc/passwd": b"root:x:0:0::/root:/bin/sh\n"}, False),
        ({"/etc/passwd": PASSWD + b"#" * PASSWD_MAX_BYTES}, False),
    ],
    ids=["copy fails", "no passwd file", "unknown user", "huge passwd file"],
)
@patch("opensandbox_server.services.docker.docker_service.docker")
def test_prepare_sandbox_runtime_tolerates_env_file_failure(mock_docker, files, expect_attempt):
    mock_docker.from_env.return_value = MagicMock()
    service = DockerSandboxService(config=_app_config())
    mock_container = _container_with_files("app", files)
    mock_container.put_archive.side_effect = DockerException("copy failed")

    with patch.object(service, "_copy_execd_to_container"), patch.object(
        service, "_install_bootstrap_script"
    ):
        service._prepare_sandbox_runtime(mock_container, "test-sandbox")

    assert mock_container.put_archive.called is expect_attempt
