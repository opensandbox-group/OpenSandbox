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

from __future__ import annotations

import base64
import io
import tarfile
from types import SimpleNamespace
from unittest.mock import MagicMock
import pytest

from opensandbox_server.services.constants import OPENSANDBOX_LIFECYCLE
from opensandbox_server.services.docker.snapshot_runtime import (
    DockerSnapshotRuntime,
    build_snapshot_image_ref,
)
from opensandbox_server.services.snapshot_models import SnapshotState
from requests.exceptions import ReadTimeout

from opensandbox_server.services.snapshot_runtime import (
    SnapshotRuntimePreflightError,
    SnapshotRuntimeUnsupportedError,
)


def _container(*, runtime: str | None = None, diff=None, commit=None, diff_error=None):
    attrs = {"HostConfig": {}}
    if runtime is not None:
        attrs["HostConfig"]["Runtime"] = runtime

    def default_commit(
        *, repository: str, tag: str, changes: list[str] | None = None
    ) -> None:
        return None

    container = SimpleNamespace(
        attrs=attrs,
        commit=commit or default_commit,
        id="ctr-1",
    )
    if diff_error is not None:
        def _raise_diff():
            raise diff_error

        container.diff = _raise_diff
    elif diff is not None:
        container.diff = lambda: diff
    else:
        # Default empty diff: safety check runs and allows ordinary runtimes.
        container.diff = lambda: []
    return container


def _docker_client(*, containers, runtimes=None, default_runtime=None):
    info = {"Runtimes": runtimes or {}}
    if default_runtime is not None:
        info["DefaultRuntime"] = default_runtime
    return SimpleNamespace(
        containers=SimpleNamespace(list=lambda **kwargs: containers),
        info=lambda: info,
        api=SimpleNamespace(timeout=60),
    )


def test_supports_synchronous_create_is_false_for_docker() -> None:
    runtime = DockerSnapshotRuntime(SimpleNamespace())

    assert runtime.supports_create_snapshot() is True
    assert runtime.supports_synchronous_create() is False


@pytest.mark.parametrize(
    ("state", "expected"),
    [
        ("Running", True),
        ("Paused", True),
        ("Pausing", False),
        ("Resuming", False),
        ("Failed", False),
    ],
)
def test_supports_snapshot_source_state(state: str, expected: bool) -> None:
    runtime = DockerSnapshotRuntime(SimpleNamespace())

    assert runtime.supports_snapshot_source_state("sbx-001", state) is expected


def test_create_snapshot_commits_container_and_marks_ready() -> None:
    commits: list[tuple[str, str, list[str] | None]] = []

    def commit(
        *, repository: str, tag: str, changes: list[str] | None = None
    ) -> None:
        commits.append((repository, tag, changes))

    container = _container(runtime="runc", commit=commit)
    docker_client = _docker_client(
        containers=[container],
        runtimes={"runc": {"path": "runc"}},
    )

    runtime = DockerSnapshotRuntime(docker_client)
    status = runtime.create_snapshot("snap-001", "sbx-001")

    assert status is not None
    assert commits == [("opensandbox-snapshots", "snap-001", None)]
    assert status.state == SnapshotState.READY
    assert status.image == build_snapshot_image_ref("snap-001")
    assert runtime.get_snapshot_status("snap-001") is None


def test_create_snapshot_marks_failed_when_sandbox_container_missing() -> None:
    docker_client = _docker_client(containers=[])

    runtime = DockerSnapshotRuntime(docker_client)
    status = runtime.create_snapshot("snap-404", "sbx-missing")

    assert status is not None
    assert status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_runtime_failed"
    assert "DOCKER::SANDBOX_NOT_FOUND" in (status.message or "")


def test_create_snapshot_marks_failed_on_timeout() -> None:
    timeout_seconds = 45

    def commit(
        *, repository: str, tag: str, changes: list[str] | None = None
    ) -> None:
        raise TimeoutError("timed out waiting for docker commit")

    container = _container(runtime="runc", commit=commit)
    docker_client = _docker_client(
        containers=[container],
        runtimes={"runc": {"path": "runc"}},
    )
    docker_client.api = SimpleNamespace(timeout=timeout_seconds)

    runtime = DockerSnapshotRuntime(docker_client)
    status = runtime.create_snapshot("snap-timeout", "sbx-001")

    assert status is not None
    assert status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_runtime_timeout"
    assert str(timeout_seconds) in (status.message or "")


def test_delete_snapshot_removes_image() -> None:
    removed: list[str] = []
    docker_client = SimpleNamespace(
        images=SimpleNamespace(remove=lambda image: removed.append(image)),
    )

    runtime = DockerSnapshotRuntime(docker_client)
    runtime.delete_snapshot("snap-001", image="opensandbox-snapshots:snap-001")

    assert removed == ["opensandbox-snapshots:snap-001"]


def test_delete_snapshot_ignores_missing_image() -> None:
    from docker.errors import ImageNotFound

    def remove(*, image: str) -> None:
        raise ImageNotFound("missing")

    docker_client = SimpleNamespace(
        images=SimpleNamespace(remove=remove),
    )

    runtime = DockerSnapshotRuntime(docker_client)
    runtime.delete_snapshot("snap-001", image="opensandbox-snapshots:snap-001")


def test_delete_snapshot_raises_on_docker_error() -> None:
    from docker.errors import DockerException

    def remove(*, image: str) -> None:
        raise DockerException("daemon unavailable")

    docker_client = SimpleNamespace(
        images=SimpleNamespace(remove=remove),
    )

    runtime = DockerSnapshotRuntime(docker_client)

    with pytest.raises(RuntimeError, match="SNAPSHOT_IMAGE_REMOVE_FAILED"):
        runtime.delete_snapshot("snap-001", image="opensandbox-snapshots:snap-001")


def test_delete_snapshot_returns_generic_conflict_on_delete_conflict() -> None:
    from docker.errors import APIError
    from fastapi import HTTPException

    response = MagicMock()
    response.status_code = 409
    response.reason = "Conflict"
    response.text = "conflict: unable to delete image because it is being used by running container"

    def remove(*, image: str) -> None:
        raise APIError("image is being used by running container", response=response)

    docker_client = SimpleNamespace(
        images=SimpleNamespace(remove=remove),
    )

    runtime = DockerSnapshotRuntime(docker_client)

    with pytest.raises(HTTPException) as exc_info:
        runtime.delete_snapshot("snap-001", image="opensandbox-snapshots:snap-001")

    assert exc_info.value.status_code == 409
    assert exc_info.value.detail["code"] == "SNAPSHOT::DELETE_CONFLICT"
    assert exc_info.value.detail["message"] == "snapshot image cannot be deleted due to a conflict"


def test_inspect_snapshot_marks_ready_when_image_exists() -> None:
    inspected: list[str] = []
    docker_client = SimpleNamespace(
        images=SimpleNamespace(get=lambda image: inspected.append(image)),
    )

    runtime = DockerSnapshotRuntime(docker_client)
    status = runtime.inspect_snapshot("snap-001")

    assert inspected == ["opensandbox-snapshots:snap-001"]
    assert status.state == SnapshotState.READY
    assert status.image == "opensandbox-snapshots:snap-001"
    assert status.reason == "snapshot_recovery_ready"


def test_inspect_snapshot_marks_failed_when_image_missing() -> None:
    from docker.errors import ImageNotFound

    def get(image: str) -> None:
        raise ImageNotFound("missing")

    docker_client = SimpleNamespace(
        images=SimpleNamespace(get=get),
    )

    runtime = DockerSnapshotRuntime(docker_client)
    status = runtime.inspect_snapshot("snap-missing")

    assert status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_recovery_missing_image"


def test_preflight_rejects_gvisor_without_overlay2_none() -> None:
    container = _container(runtime="runsc")
    docker_client = _docker_client(
        containers=[container],
        runtimes={"runsc": {"path": "/usr/bin/runsc", "runtimeArgs": ["--platform=systrap"]}},
    )
    runtime = DockerSnapshotRuntime(docker_client)

    with pytest.raises(SnapshotRuntimeUnsupportedError, match="overlay2=none"):
        runtime.preflight_create_snapshot("sbx-001")


def test_preflight_allows_gvisor_with_overlay2_none() -> None:
    container = _container(runtime="runsc")
    docker_client = _docker_client(
        containers=[container],
        runtimes={
            "runsc": {
                "path": "/usr/bin/runsc",
                "runtimeArgs": ["--platform=systrap", "--overlay2=none"],
            }
        },
    )
    runtime = DockerSnapshotRuntime(docker_client)

    runtime.preflight_create_snapshot("sbx-001")


def test_preflight_allows_gvisor_with_split_overlay2_none() -> None:
    container = _container(runtime="custom-gvisor")
    docker_client = _docker_client(
        containers=[container],
        runtimes={
            "custom-gvisor": {
                "path": "/usr/local/bin/runsc",
                "runtimeArgs": ["--overlay2", "none"],
            }
        },
    )
    runtime = DockerSnapshotRuntime(docker_client)

    runtime.preflight_create_snapshot("sbx-001")


def test_preflight_allows_ordinary_runc_runtime() -> None:
    container = _container(runtime="runc")
    docker_client = _docker_client(
        containers=[container],
        runtimes={"runc": {"path": "runc"}},
    )
    runtime = DockerSnapshotRuntime(docker_client)

    runtime.preflight_create_snapshot("sbx-001")


def test_preflight_uses_default_runtime_when_hostconfig_runtime_empty() -> None:
    container = _container(runtime="")
    docker_client = _docker_client(
        containers=[container],
        default_runtime="runsc",
        runtimes={"runsc": {"path": "/usr/bin/runsc"}},
    )
    runtime = DockerSnapshotRuntime(docker_client)

    with pytest.raises(SnapshotRuntimeUnsupportedError, match="overlay2=none"):
        runtime.preflight_create_snapshot("sbx-001")


def test_preflight_maps_list_timeout_to_preflight_error() -> None:
    """containers.list ReadTimeout must become SnapshotRuntimePreflightError (not raw 500)."""

    def list_timeout(**kwargs):
        raise ReadTimeout("Docker daemon timed out")

    docker_client = SimpleNamespace(
        containers=SimpleNamespace(list=list_timeout),
        info=lambda: {"Runtimes": {}},
        api=SimpleNamespace(timeout=60),
    )
    runtime = DockerSnapshotRuntime(docker_client)

    with pytest.raises(SnapshotRuntimePreflightError, match="timed out"):
        runtime.preflight_create_snapshot("sbx-timeout")


def test_create_snapshot_rejects_gvisor_filestore_only_diff() -> None:
    commits: list[tuple[str, str, list[str] | None]] = []

    def commit(
        *, repository: str, tag: str, changes: list[str] | None = None
    ) -> None:
        commits.append((repository, tag, changes))

    container = _container(
        runtime="runsc",
        diff=[{"Path": "/.gvisor.filestore.123"}],
        commit=commit,
    )
    docker_client = _docker_client(
        containers=[container],
        runtimes={
            "runsc": {
                "path": "/usr/bin/runsc",
                "runtimeArgs": ["--overlay2=none"],
            }
        },
    )
    runtime = DockerSnapshotRuntime(docker_client)
    status = runtime.create_snapshot("snap-fs", "sbx-001")

    assert commits == []
    assert status is not None
    assert status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_runtime_unsupported"
    assert "filestore" in (status.message or "")


def test_create_snapshot_still_commits_when_diff_has_real_paths() -> None:
    commits: list[tuple[str, str, list[str] | None]] = []

    def commit(
        *, repository: str, tag: str, changes: list[str] | None = None
    ) -> None:
        commits.append((repository, tag, changes))

    container = _container(
        runtime="runc",
        diff=[{"Path": "/root/marker"}],
        commit=commit,
    )
    docker_client = _docker_client(
        containers=[container],
        runtimes={"runc": {"path": "runc"}},
    )
    runtime = DockerSnapshotRuntime(docker_client)
    status = runtime.create_snapshot("snap-ok", "sbx-001")

    assert commits == [("opensandbox-snapshots", "snap-ok", None)]
    assert status is not None
    assert status.state == SnapshotState.READY


@pytest.mark.parametrize(
    ("env", "diff"),
    [
        (
            [f'{OPENSANDBOX_LIFECYCLE}={{"preStart":{{"command":["true"]}}}}'],
            [{"Path": "/root/.execd"}, {"Path": "/root/.execd/lifecycle.toml"}],
        ),
        (
            [
                f'{OPENSANDBOX_LIFECYCLE}={{"preStart":{{"command":["true"]}}}}',
                "EXECD_LIFECYCLE_CONFIG=/etc/opensandbox/lifecycle.toml",
            ],
            [{"Path": "/etc/opensandbox/lifecycle.toml"}],
        ),
    ],
)
def test_create_snapshot_clears_lifecycle_transport_env_after_execd_materializes_it(
    env: list[str], diff: list[dict[str, str]]
) -> None:
    commits: list[tuple[str, str, list[str] | None]] = []

    def commit(
        *, repository: str, tag: str, changes: list[str] | None = None
    ) -> None:
        commits.append((repository, tag, changes))

    container = _container(runtime="runc", diff=diff, commit=commit)
    container.attrs["Config"] = {"Env": env}
    docker_client = _docker_client(
        containers=[container],
        runtimes={"runc": {"path": "runc"}},
    )

    runtime = DockerSnapshotRuntime(docker_client)
    status = runtime.create_snapshot("snap-hooks", "sbx-001")

    assert status is not None
    assert status.state == SnapshotState.READY
    assert commits == [
        ("opensandbox-snapshots", "snap-hooks", [f"ENV {OPENSANDBOX_LIFECYCLE}="])
    ]


@pytest.mark.parametrize(
    "diff",
    [
        [{"Path": "/opt/opensandbox/.env"}],
        [{"Path": "/root/.execd"}],
        [{"Path": "/root/.execd/lifecycle.toml"}],
        [{"Path": "/tmp/opensandbox-execd"}],
    ],
)
def test_snapshot_fails_closed_before_execd_materializes_lifecycle_hooks(
    diff: list[dict[str, str]],
) -> None:
    """Snapshotting before execd starts fails closed in both preflight and
    commit (even if a pre-script created ~/.execd, /tmp/opensandbox-execd, or
    touched lifecycle.toml), never silently dropping pending hooks."""
    commits: list[tuple[str, str, list[str] | None]] = []

    def commit(
        *, repository: str, tag: str, changes: list[str] | None = None
    ) -> None:
        commits.append((repository, tag, changes))

    container = _container(runtime="runc", diff=diff, commit=commit)
    container.attrs["Config"] = {
        "Env": [f'{OPENSANDBOX_LIFECYCLE}={{"preStart":{{"command":["true"]}}}}']
    }
    container.attrs["State"] = {"Running": True, "Paused": False}
    container.logs = lambda **kwargs: iter([b"sourcing pre-script\n"])
    container.top = lambda: {
        "Titles": ["PID", "CMD"],
        "Processes": [
            ["1", "/bin/sh /opt/opensandbox/bootstrap.sh sleep infinity"],
            ["7", "sleep 60"],
        ],
    }
    docker_client = _docker_client(
        containers=[container],
        runtimes={"runc": {"path": "runc"}},
    )

    runtime = DockerSnapshotRuntime(docker_client)
    with pytest.raises(SnapshotRuntimePreflightError, match="initializing lifecycle hooks"):
        runtime.preflight_create_snapshot("sbx-001")

    status = runtime.create_snapshot("snap-pre-execd", "sbx-001")
    assert status is not None
    assert status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_runtime_not_ready"
    assert commits == []


def test_snapshot_fails_closed_when_paused_after_erasing_all_materialization_evidence() -> None:
    """If config and temp dirs were deleted and startup logs rotated while paused,
    fail closed rather than preserving OPENSANDBOX_LIFECYCLE and resurrecting hooks."""
    commits: list[tuple[str, str, list[str] | None]] = []

    def commit(
        *, repository: str, tag: str, changes: list[str] | None = None
    ) -> None:
        commits.append((repository, tag, changes))

    container = _container(
        runtime="runc",
        diff=[{"Path": "/opt/opensandbox/.env"}],
        commit=commit,
    )
    container.attrs["Config"] = {
        "Env": [f'{OPENSANDBOX_LIFECYCLE}={{"preStart":{{"command":["true"]}}}}']
    }
    container.attrs["State"] = {"Running": True, "Paused": True}
    container.logs = lambda **kwargs: iter([b"rotated workload output\n"])
    docker_client = _docker_client(
        containers=[container],
        runtimes={"runc": {"path": "runc"}},
    )

    runtime = DockerSnapshotRuntime(docker_client)
    with pytest.raises(SnapshotRuntimePreflightError, match="initializing lifecycle hooks"):
        runtime.preflight_create_snapshot("sbx-001")

    status = runtime.create_snapshot("snap-ambiguous-paused", "sbx-001")
    assert status is not None
    assert status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_runtime_not_ready"
    assert commits == []


@pytest.mark.parametrize("paused", [False, True])
def test_create_snapshot_clears_lifecycle_transport_after_in_guest_config_deletion(
    paused: bool,
) -> None:
    """Deleting ~/.execd and /tmp/opensandbox-execd after startup must not
    resurrect creation-time hooks even after hundreds of trailing log lines."""
    commits: list[tuple[str, str, list[str] | None]] = []

    def commit(
        *, repository: str, tag: str, changes: list[str] | None = None
    ) -> None:
        commits.append((repository, tag, changes))

    container = _container(
        runtime="runc",
        diff=[{"Path": "/opt/opensandbox/.env"}],
        commit=commit,
    )
    container.attrs["Config"] = {
        "Env": [f'{OPENSANDBOX_LIFECYCLE}={{"preStart":{{"command":["true"]}}}}']
    }
    container.attrs["State"] = {"Running": True, "Paused": paused}
    startup_and_noise = (
        b"starting OpenSandbox Execd daemon at /opt/opensandbox/execd.\n"
        b"isolation: available=false isolator=none version=\n"
        + b"workload log line\n" * 500
    )
    container.logs = lambda **kwargs: iter([startup_and_noise[:40], startup_and_noise[40:]])
    if not paused:
        container.top = lambda: {
            "Titles": ["PID", "CMD"],
            "Processes": [
                ["1", "/bin/sh /opt/opensandbox/bootstrap.sh sleep infinity"],
                ["8", "/opt/opensandbox/execd --lifecycle-startup-status-file /tmp/s"],
                ["15", "sleep infinity"],
            ],
        }
    docker_client = _docker_client(
        containers=[container],
        runtimes={"runc": {"path": "runc"}},
    )

    runtime = DockerSnapshotRuntime(docker_client)
    status = runtime.create_snapshot("snap-deleted-hooks", "sbx-001")

    assert status is not None
    assert status.state == SnapshotState.READY
    assert commits == [
        (
            "opensandbox-snapshots",
            "snap-deleted-hooks",
            [f"ENV {OPENSANDBOX_LIFECYCLE}="],
        )
    ]


def test_create_snapshot_clears_lifecycle_transport_when_execd_exited_after_materializing() -> None:
    """If execd later dies while the entrypoint keeps the container Running,
    persisted config or startup logs still prove materialization completed."""
    commits: list[tuple[str, str, list[str] | None]] = []

    def commit(
        *, repository: str, tag: str, changes: list[str] | None = None
    ) -> None:
        commits.append((repository, tag, changes))

    container = _container(
        runtime="runc",
        diff=[
            {"Path": "/root/.execd/lifecycle.toml"},
            {"Path": "/tmp/opensandbox-execd"},
        ],
        commit=commit,
    )
    container.attrs["Config"] = {
        "Env": [f'{OPENSANDBOX_LIFECYCLE}={{"preStart":{{"command":["true"]}}}}']
    }
    container.attrs["State"] = {"Running": True, "Paused": False}
    container.logs = lambda **kwargs: iter(
        [b"isolation: available=false isolator=none version=\n"]
    )
    container.top = lambda: {
        "Titles": ["PID", "CMD"],
        "Processes": [
            ["1", "/bin/sh /opt/opensandbox/bootstrap.sh sleep infinity"],
            ["15", "sleep infinity"],
        ],
    }
    docker_client = _docker_client(
        containers=[container],
        runtimes={"runc": {"path": "runc"}},
    )

    runtime = DockerSnapshotRuntime(docker_client)
    status = runtime.create_snapshot("snap-dead-execd", "sbx-001")

    assert status is not None
    assert status.state == SnapshotState.READY
    assert commits == [
        (
            "opensandbox-snapshots",
            "snap-dead-execd",
            [f"ENV {OPENSANDBOX_LIFECYCLE}="],
        )
    ]


@pytest.mark.parametrize(
    ("extra_env", "mounts"),
    [
        ([], [{"Type": "volume", "Destination": "/root/.execd"}]),
        ([], [{"Type": "bind", "Destination": "/root"}]),
        (
            ["EXECD_LIFECYCLE_CONFIG=/mnt/config/lifecycle.toml"],
            [{"Type": "volume", "Destination": "/mnt/config"}],
        ),
    ],
)
def test_snapshot_rejects_mounted_lifecycle_config_path(
    extra_env: list[str],
    mounts: list[dict[str, str]],
) -> None:
    """When lifecycle.toml lives under a mounted volume/bind, docker commit
    excludes it; fail closed instead of clearing the only remaining copy."""
    commits: list[tuple[str, str, list[str] | None]] = []

    def commit(
        *, repository: str, tag: str, changes: list[str] | None = None
    ) -> None:
        commits.append((repository, tag, changes))

    container = _container(runtime="runc", diff=[], commit=commit)
    container.attrs["Config"] = {
        "Env": [
            f'{OPENSANDBOX_LIFECYCLE}={{"preStart":{{"command":["true"]}}}}',
            *extra_env,
        ]
    }
    container.attrs["Mounts"] = mounts
    container.logs = lambda **kwargs: iter(
        [b"isolation: available=false isolator=none version=\n"]
    )
    docker_client = _docker_client(
        containers=[container],
        runtimes={"runc": {"path": "runc"}},
    )

    runtime = DockerSnapshotRuntime(docker_client)
    with pytest.raises(SnapshotRuntimeUnsupportedError, match="docker commit excludes"):
        runtime.preflight_create_snapshot("sbx-001")

    status = runtime.create_snapshot("snap-mounted-cfg", "sbx-001")
    assert status is not None
    assert status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_runtime_unsupported"
    assert commits == []


def test_create_snapshot_scans_past_large_prescript_logs_in_paused_container() -> None:
    """A verbose pre-script (>256 KiB) followed by config deletion and pause
    still finds execd's startup marker via chunked sliding-window log scan."""
    commits: list[tuple[str, str, list[str] | None]] = []

    def commit(
        *, repository: str, tag: str, changes: list[str] | None = None
    ) -> None:
        commits.append((repository, tag, changes))

    container = _container(
        runtime="runc",
        diff=[{"Path": "/opt/opensandbox/.env"}],
        commit=commit,
    )
    container.attrs["Config"] = {
        "Env": [f'{OPENSANDBOX_LIFECYCLE}={{"preStart":{{"command":["true"]}}}}']
    }
    container.attrs["State"] = {"Running": True, "Paused": True}
    # Split the marker across two chunks after 512 KiB of pre-script output.
    chunks = [b"x" * 65536 for _ in range(8)] + [
        b"isolation: avail",
        b"able=true isolator=bwrap\n",
    ]
    container.logs = lambda **kwargs: iter(chunks)
    docker_client = _docker_client(
        containers=[container],
        runtimes={"runc": {"path": "runc"}},
    )

    runtime = DockerSnapshotRuntime(docker_client)
    status = runtime.create_snapshot("snap-large-logs", "sbx-001")

    assert status is not None
    assert status.state == SnapshotState.READY
    assert commits == [
        (
            "opensandbox-snapshots",
            "snap-large-logs",
            [f"ENV {OPENSANDBOX_LIFECYCLE}="],
        )
    ]


def _persisted_config_log_line(
    raw_path: str,
    real_path: str | None = None,
    *,
    ts: str | None = None,
) -> bytes:
    effective_real = real_path or raw_path
    raw_b64 = base64.b64encode(raw_path.encode("utf-8")).decode("ascii")
    real_b64 = base64.b64encode(effective_real.encode("utf-8")).decode("ascii")
    ts_field = f'"ts":"{ts}",' if ts is not None else ""
    return (
        f'{{"level":"info",{ts_field}"msg":"lifecycle: persisted config '
        f"path_b64={raw_b64} real_path_b64={real_b64} path={raw_path}\"}}\n"
    ).encode("utf-8")


@pytest.mark.parametrize(
    ("mounts", "host_config_extra", "raw_path", "real_path"),
    [
        # Pre-script exports EXECD_LIFECYCLE_CONFIG onto a mounted volume.
        (
            [{"Type": "volume", "Destination": "/mnt/vol"}],
            {},
            "/mnt/vol/lifecycle.toml",
            "/mnt/vol/lifecycle.toml",
        ),
        # Pre-script exports HOME onto a bind mount configured in HostConfig.Binds.
        (
            [],
            {"Binds": ["/host/dir:/mnt/home:rw"]},
            "/mnt/home/.execd/lifecycle.toml",
            "/mnt/home/.execd/lifecycle.toml",
        ),
        # Pre-script symlinks ~/.execd onto a tmpfs mount.
        (
            [],
            {"Tmpfs": {"/tmp": "rw,noexec"}},
            "/root/.execd/lifecycle.toml",
            "/tmp/hooks/lifecycle.toml",
        ),
        # Pre-script points EXECD_LIFECYCLE_CONFIG under /dev/shm even with empty Mounts.
        (
            [],
            {},
            "/dev/shm/lifecycle.toml",
            "/dev/shm/lifecycle.toml",
        ),
    ],
)
def test_snapshot_rejects_prescript_redirected_mounted_lifecycle_config(
    mounts: list[dict[str, str]],
    host_config_extra: dict,
    raw_path: str,
    real_path: str,
) -> None:
    """When EXECD_BOOTSTRAP_PRE_SCRIPT redirects EXECD_LIFECYCLE_CONFIG or HOME
    onto a volume/bind/tmpfs, snapshot creation resolves the post-bootstrap path
    reported by execd and rejects rather than clearing OPENSANDBOX_LIFECYCLE."""
    commits: list[tuple[str, str, list[str] | None]] = []

    def commit(
        *, repository: str, tag: str, changes: list[str] | None = None
    ) -> None:
        commits.append((repository, tag, changes))

    container = _container(
        runtime="runc",
        diff=[{"Path": "/opt/opensandbox/.env"}],
        commit=commit,
    )
    container.attrs["Config"] = {
        "Env": [
            f'{OPENSANDBOX_LIFECYCLE}={{"preStart":{{"command":["true"]}}}}',
            "EXECD_BOOTSTRAP_PRE_SCRIPT=/opt/pre.sh",
        ]
    }
    container.attrs["Mounts"] = mounts
    container.attrs["HostConfig"].update(host_config_extra)
    container.logs = lambda **kwargs: iter(
        [
            b"sourcing pre-script /opt/pre.sh\n",
            _persisted_config_log_line(raw_path, real_path),
            b"isolation: available=false isolator=none version=\n",
        ]
    )
    docker_client = _docker_client(
        containers=[container],
        runtimes={"runc": {"path": "runc"}},
    )

    runtime = DockerSnapshotRuntime(docker_client)
    with pytest.raises(SnapshotRuntimeUnsupportedError, match="docker commit excludes"):
        runtime.preflight_create_snapshot("sbx-001")

    status = runtime.create_snapshot("snap-prescript-mount", "sbx-001")
    assert status is not None
    assert status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_runtime_unsupported"
    assert commits == []


def test_snapshot_rejects_prescript_when_legacy_execd_does_not_report_path() -> None:
    """If EXECD_BOOTSTRAP_PRE_SCRIPT is set on an older execd image that does
    not log the effective config path, fail closed rather than guessing from
    immutable inspect env."""
    commits: list[tuple[str, str, list[str] | None]] = []

    def commit(
        *, repository: str, tag: str, changes: list[str] | None = None
    ) -> None:
        commits.append((repository, tag, changes))

    container = _container(
        runtime="runc",
        diff=[{"Path": "/opt/opensandbox/.env"}],
        commit=commit,
    )
    container.attrs["Config"] = {
        "Env": [
            f'{OPENSANDBOX_LIFECYCLE}={{"preStart":{{"command":["true"]}}}}',
            "EXECD_BOOTSTRAP_PRE_SCRIPT=/opt/pre.sh",
        ]
    }
    container.logs = lambda **kwargs: iter(
        [
            b"sourcing pre-script /opt/pre.sh\n",
            b"isolation: available=false isolator=none version=\n",
        ]
    )
    docker_client = _docker_client(
        containers=[container],
        runtimes={"runc": {"path": "runc"}},
    )

    runtime = DockerSnapshotRuntime(docker_client)
    with pytest.raises(SnapshotRuntimeUnsupportedError, match="EXECD_BOOTSTRAP_PRE_SCRIPT"):
        runtime.preflight_create_snapshot("sbx-001")

    status = runtime.create_snapshot("snap-prescript-legacy", "sbx-001")
    assert status is not None
    assert status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_runtime_unsupported"
    assert commits == []


def test_snapshot_allows_prescript_redirect_to_committed_rootfs_path() -> None:
    """When a rootfs EXECD_BOOTSTRAP_PRE_SCRIPT redirects EXECD_LIFECYCLE_CONFIG
    to an unmounted rootfs path, snapshot succeeds even across byte-split logs."""
    commits: list[tuple[str, str, list[str] | None]] = []

    def commit(
        *, repository: str, tag: str, changes: list[str] | None = None
    ) -> None:
        commits.append((repository, tag, changes))

    container = _container(
        runtime="runc",
        diff=[{"Path": "/etc/hooks/lifecycle.toml"}],
        commit=commit,
    )
    container.attrs["Config"] = {
        "Env": [
            f'{OPENSANDBOX_LIFECYCLE}={{"preStart":{{"command":["true"]}}}}',
            "EXECD_BOOTSTRAP_PRE_SCRIPT=/opt/pre.sh",
        ]
    }
    container.attrs["Mounts"] = [{"Type": "volume", "Destination": "/mnt/data"}]
    log_payload = (
        b"sourcing pre-script /opt/pre.sh\n"
        + _persisted_config_log_line("/etc/hooks/lifecycle.toml")
        + b"isolation: available=false isolator=none version=\n"
    )
    # Feed 7-byte chunks to exercise chunk-boundary buffering of path_b64/real_path_b64.
    container.logs = lambda **kwargs: (
        log_payload[i : i + 7] for i in range(0, len(log_payload), 7)
    )
    docker_client = _docker_client(
        containers=[container],
        runtimes={"runc": {"path": "runc"}},
    )

    runtime = DockerSnapshotRuntime(docker_client)
    runtime.preflight_create_snapshot("sbx-001")
    status = runtime.create_snapshot("snap-prescript-rootfs", "sbx-001")

    assert status is not None
    assert status.state == SnapshotState.READY
    assert commits == [
        (
            "opensandbox-snapshots",
            "snap-prescript-rootfs",
            [f"ENV {OPENSANDBOX_LIFECYCLE}="],
        )
    ]


def test_snapshot_rejects_mounted_prescript_redirecting_to_rootfs_path() -> None:
    """If a mounted EXECD_BOOTSTRAP_PRE_SCRIPT redirects lifecycle config to a
    non-default rootfs path, restoring without that mount loses the redirection."""
    commits: list[tuple[str, str, list[str] | None]] = []

    def commit(
        *, repository: str, tag: str, changes: list[str] | None = None
    ) -> None:
        commits.append((repository, tag, changes))

    container = _container(
        runtime="runc",
        diff=[{"Path": "/etc/hooks/lifecycle.toml"}],
        commit=commit,
    )
    container.attrs["Config"] = {
        "Env": [
            f'{OPENSANDBOX_LIFECYCLE}={{"preStart":{{"command":["true"]}}}}',
            "EXECD_BOOTSTRAP_PRE_SCRIPT=/mnt/scripts/pre.sh",
        ]
    }
    container.attrs["Mounts"] = [{"Type": "bind", "Destination": "/mnt/scripts"}]
    container.logs = lambda **kwargs: iter(
        [
            _persisted_config_log_line("/etc/hooks/lifecycle.toml"),
            b"isolation: available=false isolator=none version=\n",
        ]
    )
    docker_client = _docker_client(
        containers=[container],
        runtimes={"runc": {"path": "runc"}},
    )

    runtime = DockerSnapshotRuntime(docker_client)
    with pytest.raises(SnapshotRuntimeUnsupportedError, match="EXECD_BOOTSTRAP_PRE_SCRIPT"):
        runtime.preflight_create_snapshot("sbx-001")

    status = runtime.create_snapshot("snap-mounted-prescript", "sbx-001")
    assert status is not None
    assert status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_runtime_unsupported"
    assert commits == []


@pytest.mark.parametrize(
    ("mounts", "host_config_extra"),
    [
        ([], {"Tmpfs": {"/tmp": "rw,noexec,nosuid"}}),
        ([{"Type": "bind", "Destination": "/tmp"}], {}),
    ],
)
def test_snapshot_fails_closed_when_tmp_is_mounted_and_execd_delayed_before_load_config(
    mounts: list[dict[str, str]],
    host_config_extra: dict,
) -> None:
    """Classic-mode sandboxes with /tmp on a bind/tmpfs hide /tmp/execd-lifecycle.*
    from container.diff while docker top already lists bootstrap + execd; must fail
    closed until execd logs post-LoadConfig completion."""
    commits: list[tuple[str, str, list[str] | None]] = []

    def commit(
        *, repository: str, tag: str, changes: list[str] | None = None
    ) -> None:
        commits.append((repository, tag, changes))

    container = _container(
        runtime="runc",
        diff=[{"Path": "/opt/opensandbox/.env"}],
        commit=commit,
    )
    container.attrs["Config"] = {
        "Env": [f'{OPENSANDBOX_LIFECYCLE}={{"preStart":{{"command":["true"]}}}}']
    }
    container.attrs["State"] = {"Running": True, "Paused": False}
    container.attrs["Mounts"] = mounts
    container.attrs["HostConfig"].update(host_config_extra)
    container.logs = lambda **kwargs: iter(
        [b"starting OpenSandbox Execd daemon at /opt/opensandbox/execd.\n"]
    )
    container.top = lambda: {
        "Titles": ["PID", "CMD"],
        "Processes": [
            ["1", "/bin/sh /opt/opensandbox/bootstrap.sh sleep infinity"],
            [
                "8",
                "/opt/opensandbox/execd --lifecycle-startup-status-file "
                "/tmp/execd-lifecycle.abc123/status",
            ],
        ],
    }
    docker_client = _docker_client(
        containers=[container],
        runtimes={"runc": {"path": "runc"}},
    )

    runtime = DockerSnapshotRuntime(docker_client)
    with pytest.raises(SnapshotRuntimePreflightError, match="initializing lifecycle hooks"):
        runtime.preflight_create_snapshot("sbx-001")

    status = runtime.create_snapshot("snap-mounted-tmp-race", "sbx-001")
    assert status is not None
    assert status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_runtime_not_ready"
    assert commits == []


def test_snapshot_rejects_legacy_execd_symlink_into_mounted_path() -> None:
    """With legacy execd and ~/.execd symlinked onto a mount, archive stat
    inspection resolves linkTarget and rejects the snapshot."""
    commits: list[tuple[str, str, list[str] | None]] = []

    def commit(
        *, repository: str, tag: str, changes: list[str] | None = None
    ) -> None:
        commits.append((repository, tag, changes))

    container = _container(runtime="runc", diff=[], commit=commit)
    container.attrs["Config"] = {
        "Env": [f'{OPENSANDBOX_LIFECYCLE}={{"preStart":{{"command":["true"]}}}}']
    }
    container.attrs["Mounts"] = [{"Type": "volume", "Destination": "/mnt/hooks"}]
    container.logs = lambda **kwargs: iter(
        [b"isolation: available=false isolator=none version=\n"]
    )
    stat_map = {
        "/root": {"name": "root", "linkTarget": ""},
        "/root/.execd": {"name": ".execd", "linkTarget": "/mnt/hooks"},
    }
    container.get_archive = lambda path: (iter(()), stat_map.get(path, {"linkTarget": ""}))
    docker_client = _docker_client(
        containers=[container],
        runtimes={"runc": {"path": "runc"}},
    )

    runtime = DockerSnapshotRuntime(docker_client)
    with pytest.raises(SnapshotRuntimeUnsupportedError, match="docker commit excludes"):
        runtime.preflight_create_snapshot("sbx-001")

    status = runtime.create_snapshot("snap-symlink-mount", "sbx-001")
    assert status is not None
    assert status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_runtime_unsupported"
    assert commits == []


def test_snapshot_rejects_symlinked_prescript_pointing_to_mounted_path() -> None:
    """If /opt/pre.sh symlinks to /mnt/scripts/pre.sh and redirects lifecycle
    config onto rootfs, restoring without /mnt/scripts leaves a dangling symlink."""
    commits: list[tuple[str, str, list[str] | None]] = []

    def commit(
        *, repository: str, tag: str, changes: list[str] | None = None
    ) -> None:
        commits.append((repository, tag, changes))

    container = _container(
        runtime="runc",
        diff=[{"Path": "/etc/hooks/lifecycle.toml"}],
        commit=commit,
    )
    container.attrs["Config"] = {
        "Env": [
            f'{OPENSANDBOX_LIFECYCLE}={{"preStart":{{"command":["true"]}}}}',
            "EXECD_BOOTSTRAP_PRE_SCRIPT=/opt/pre.sh",
        ]
    }
    container.attrs["Mounts"] = [{"Type": "bind", "Destination": "/mnt/scripts"}]
    container.logs = lambda **kwargs: iter(
        [
            _persisted_config_log_line("/etc/hooks/lifecycle.toml"),
            b"isolation: available=false isolator=none version=\n",
        ]
    )
    stat_map = {
        "/etc": {"linkTarget": ""},
        "/etc/hooks": {"linkTarget": ""},
        "/etc/hooks/lifecycle.toml": {"linkTarget": ""},
        "/opt": {"linkTarget": ""},
        "/opt/pre.sh": {"linkTarget": "/mnt/scripts/pre.sh"},
    }
    container.get_archive = lambda path: (iter(()), stat_map.get(path, {"linkTarget": ""}))
    docker_client = _docker_client(
        containers=[container],
        runtimes={"runc": {"path": "runc"}},
    )

    runtime = DockerSnapshotRuntime(docker_client)
    with pytest.raises(SnapshotRuntimeUnsupportedError, match="EXECD_BOOTSTRAP_PRE_SCRIPT"):
        runtime.preflight_create_snapshot("sbx-001")

    status = runtime.create_snapshot("snap-symlink-prescript", "sbx-001")
    assert status is not None
    assert status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_runtime_unsupported"
    assert commits == []


def _tar_single_file(name: str, content: bytes, *, mtime: int) -> bytes:
    tar_buf = io.BytesIO()
    with tarfile.open(fileobj=tar_buf, mode="w") as tf:
        info = tarfile.TarInfo(name=name)
        info.size = len(content)
        info.mtime = mtime
        tf.addfile(info, io.BytesIO(content))
    return tar_buf.getvalue()


def test_snapshot_supports_execd_log_file_redirection() -> None:
    """When EXECD_LOG_FILE redirects execd logs away from container stdout,
    archive inspection of EXECD_LOG_FILE proves post-LoadConfig completion once
    correlated to the current container start (even within the same ms as
    RFC3339Nano StartedAt and non-UTC zap +HHMM offsets)."""
    commits: list[tuple[str, str, list[str] | None]] = []

    def commit(
        *, repository: str, tag: str, changes: list[str] | None = None
    ) -> None:
        commits.append((repository, tag, changes))

    # StartedAt is 2026-12-07T06:30:10.512890123Z (epoch 1796625010.512890123);
    # zap's ISO8601TimeEncoder truncates sub-ms nanoseconds to .512+0800.
    started_at = "2026-12-07T06:30:10.512890123Z"
    log_content = (
        _persisted_config_log_line(
            "/root/.execd/lifecycle.toml",
            ts="2026-12-07T14:30:10.512+0800",
        )
        + b'{"level":"info","ts":"2026-12-07T14:30:10.515+0800","msg":"isolation: available=false isolator=none version="}\n'
    )
    tar_bytes = _tar_single_file("execd.log", log_content, mtime=1796625010)

    container = _container(
        runtime="runc",
        diff=[
            {"Path": "/root/.execd/lifecycle.toml"},
            {"Path": "/var/log/execd.log"},
        ],
        commit=commit,
    )
    container.attrs["Config"] = {
        "Env": [
            f'{OPENSANDBOX_LIFECYCLE}={{"preStart":{{"command":["true"]}}}}',
            "EXECD_LOG_FILE=/var/log/execd.log",
        ]
    }
    container.attrs["State"] = {
        "Running": True,
        "Paused": False,
        "StartedAt": started_at,
    }
    container.logs = lambda **kwargs: iter([b"OpenSandbox Execd\n"])

    def get_archive(path: str):
        if path == "/var/log/execd.log":
            return iter([tar_bytes[:32], tar_bytes[32:]]), {"name": "execd.log", "linkTarget": ""}
        return iter(()), {"linkTarget": ""}

    container.get_archive = get_archive
    docker_client = _docker_client(
        containers=[container],
        runtimes={"runc": {"path": "runc"}},
    )

    runtime = DockerSnapshotRuntime(docker_client)
    runtime.preflight_create_snapshot("sbx-001")
    status = runtime.create_snapshot("snap-log-file", "sbx-001")

    assert status is not None
    assert status.state == SnapshotState.READY
    assert commits == [
        (
            "opensandbox-snapshots",
            "snap-log-file",
            [f"ENV {OPENSANDBOX_LIFECYCLE}="],
        )
    ]


@pytest.mark.parametrize(
    ("env_entry", "diff_paths", "mtime", "log_content"),
    [
        # Inherited EXECD_LOG_FILE from previous snapshot image, untouched by current start.
        (
            "EXECD_LOG_FILE=/var/log/execd.log",
            [{"Path": "/opt/opensandbox/.env"}],
            1796624000,
            _persisted_config_log_line(
                "/root/.execd/lifecycle.toml",
                ts="2026-12-07T06:13:20.100Z",
            )
            + b'{"level":"info","ts":"2026-12-07T06:13:20.105Z","msg":"isolation: available=false isolator=none version="}\n',
        ),
        # Current container already opened/appended pre-LoadConfig logs to inherited
        # OPENSANDBOX_LOG_OUTPUT file (in diff + fresh mtime), but LoadConfig has not run yet.
        (
            "OPENSANDBOX_LOG_OUTPUT=/var/log/execd.log",
            [{"Path": "/var/log/execd.log"}],
            1796625011,
            _persisted_config_log_line(
                "/root/.execd/lifecycle.toml",
                ts="2026-12-07T06:13:20.100Z",
            )
            + b'{"level":"info","ts":"2026-12-07T06:13:20.105Z","msg":"isolation: available=false isolator=none version="}\n'
            + b'{"level":"warn","ts":"2026-12-07T06:30:11.010Z","msg":"qos: init mode is off"}\n',
        ),
        # Inherited rootfs log file with skewed future timestamp but absent from container diff.
        (
            "EXECD_LOG_FILE=/var/log/execd.log",
            [{"Path": "/opt/opensandbox/.env"}],
            1796629000,
            _persisted_config_log_line(
                "/root/.execd/lifecycle.toml",
                ts="2026-12-07T07:36:40.000Z",
            ),
        ),
    ],
)
def test_snapshot_rejects_inherited_file_log_before_current_execd_load_config(
    env_entry: str,
    diff_paths: list[dict[str, str]],
    mtime: int,
    log_content: bytes,
) -> None:
    """Restoring a snapshot that already contains EXECD_LOG_FILE / OPENSANDBOX_LOG_OUTPUT
    with replacement hooks must fail closed until the current start logs post-LoadConfig."""
    commits: list[tuple[str, str, list[str] | None]] = []

    def commit(
        *, repository: str, tag: str, changes: list[str] | None = None
    ) -> None:
        commits.append((repository, tag, changes))

    tar_bytes = _tar_single_file("execd.log", log_content, mtime=mtime)
    container = _container(runtime="runc", diff=diff_paths, commit=commit)
    container.attrs["Config"] = {
        "Env": [
            f'{OPENSANDBOX_LIFECYCLE}={{"preStart":{{"command":["echo","replacement"]}}}}',
            env_entry,
        ]
    }
    container.attrs["State"] = {
        "Running": True,
        "Paused": False,
        "StartedAt": "2026-12-07T06:30:10.500000000Z",
    }
    container.logs = lambda **kwargs: iter([b"OpenSandbox Execd\n"])

    def get_archive(path: str):
        if path == "/var/log/execd.log":
            return iter([tar_bytes]), {"name": "execd.log", "linkTarget": ""}
        return iter(()), {"linkTarget": ""}

    container.get_archive = get_archive
    docker_client = _docker_client(
        containers=[container],
        runtimes={"runc": {"path": "runc"}},
    )

    runtime = DockerSnapshotRuntime(docker_client)
    with pytest.raises(SnapshotRuntimePreflightError, match="initializing lifecycle hooks"):
        runtime.preflight_create_snapshot("sbx-001")

    status = runtime.create_snapshot("snap-stale-file-log", "sbx-001")
    assert status is not None
    assert status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_runtime_not_ready"
    assert commits == []


def test_snapshot_skips_inherited_file_log_paths_and_validates_current_start_path() -> None:
    """When EXECD_LOG_FILE appends after an inherited marker from an earlier boot,
    path validation uses the current start's persisted path rather than the stale one."""
    commits: list[tuple[str, str, list[str] | None]] = []

    def commit(
        *, repository: str, tag: str, changes: list[str] | None = None
    ) -> None:
        commits.append((repository, tag, changes))

    log_content = (
        _persisted_config_log_line(
            "/root/.execd/lifecycle.toml",
            ts="2026-12-07T06:10:00.100Z",
        )
        + _persisted_config_log_line(
            "/mnt/vol/lifecycle.toml",
            ts="2026-12-07T06:30:11.050Z",
        )
    )
    tar_bytes = _tar_single_file("execd.log", log_content, mtime=1796625011)

    container = _container(
        runtime="runc",
        diff=[{"Path": "/var/log/execd.log"}],
        commit=commit,
    )
    container.attrs["Config"] = {
        "Env": [
            f'{OPENSANDBOX_LIFECYCLE}={{"preStart":{{"command":["true"]}}}}',
            "EXECD_BOOTSTRAP_PRE_SCRIPT=/opt/pre.sh",
            "EXECD_LOG_FILE=/var/log/execd.log",
        ]
    }
    container.attrs["Mounts"] = [{"Type": "volume", "Destination": "/mnt/vol"}]
    container.attrs["State"] = {
        "Running": True,
        "Paused": False,
        "StartedAt": "2026-12-07T06:30:10.500000000Z",
    }
    container.logs = lambda **kwargs: iter([b"sourcing pre-script /opt/pre.sh\n"])

    def get_archive(path: str):
        if path == "/var/log/execd.log":
            return iter([tar_bytes]), {"name": "execd.log", "linkTarget": ""}
        return iter(()), {"linkTarget": ""}

    container.get_archive = get_archive
    docker_client = _docker_client(
        containers=[container],
        runtimes={"runc": {"path": "runc"}},
    )

    runtime = DockerSnapshotRuntime(docker_client)
    with pytest.raises(SnapshotRuntimeUnsupportedError, match="docker commit excludes"):
        runtime.preflight_create_snapshot("sbx-001")

    status = runtime.create_snapshot("snap-appended-mounted", "sbx-001")
    assert status is not None
    assert status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_runtime_unsupported"
    assert commits == []

def test_create_snapshot_aborts_when_diff_inspection_fails() -> None:
    commits: list[tuple[str, str, list[str] | None]] = []

    def commit(
        *, repository: str, tag: str, changes: list[str] | None = None
    ) -> None:
        commits.append((repository, tag, changes))

    container = _container(
        runtime="runc",
        diff_error=RuntimeError("diff endpoint denied"),
        commit=commit,
    )
    docker_client = _docker_client(
        containers=[container],
        runtimes={"runc": {"path": "runc"}},
    )
    runtime = DockerSnapshotRuntime(docker_client)
    status = runtime.create_snapshot("snap-diff-fail", "sbx-001")

    assert commits == []
    assert status is not None
    assert status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_runtime_unsupported"
    assert "filesystem diff" in (status.message or "")
    assert "diff endpoint denied" in (status.message or "")


def test_create_snapshot_aborts_when_diff_api_unavailable() -> None:
    commits: list[tuple[str, str, list[str] | None]] = []

    def commit(
        *, repository: str, tag: str, changes: list[str] | None = None
    ) -> None:
        commits.append((repository, tag, changes))

    # No container.diff and no api.diff → safety check cannot run.
    container = SimpleNamespace(
        attrs={"HostConfig": {"Runtime": "runc"}},
        commit=commit,
        id="ctr-1",
    )
    docker_client = _docker_client(
        containers=[container],
        runtimes={"runc": {"path": "runc"}},
    )
    runtime = DockerSnapshotRuntime(docker_client)
    status = runtime.create_snapshot("snap-no-diff-api", "sbx-001")

    assert commits == []
    assert status is not None
    assert status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_runtime_unsupported"
    assert "diff API is unavailable" in (status.message or "")

