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

from contextlib import contextmanager
import threading
from types import SimpleNamespace
from unittest.mock import MagicMock

import pytest
from docker.errors import DockerException, ImageNotFound
from requests.exceptions import ConnectTimeout, ReadTimeout

from opensandbox_server.services.docker.snapshot_runtime import (
    DockerSnapshotRuntime,
    build_snapshot_image_ref,
)
from opensandbox_server.services.snapshot_models import SnapshotState
from opensandbox_server.services.snapshot_runtime import (
    SnapshotRuntimePreflightError,
    SnapshotRuntimeUnsupportedError,
)


def _container(*, runtime: str | None = None, diff=None, commit=None, diff_error=None):
    attrs = {"HostConfig": {}, "Config": {"Env": []}}
    if runtime is not None:
        attrs["HostConfig"]["Runtime"] = runtime

    def default_commit(*, repository: str, tag: str) -> None:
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
    commits: list[tuple[str, str]] = []

    def commit(*, repository: str, tag: str) -> None:
        commits.append((repository, tag))

    container = _container(runtime="runc", commit=commit)
    container.attrs["Config"]["Env"] = ["OPENSANDBOX_LIFECYCLE_OTHER=value"]
    docker_client = _docker_client(
        containers=[container],
        runtimes={"runc": {"path": "runc"}},
    )

    runtime = DockerSnapshotRuntime(docker_client)
    runtime.preflight_create_snapshot("sbx-001")
    status = runtime.create_snapshot("snap-001", "sbx-001")

    assert status is not None
    assert commits == [("opensandbox-snapshots", "snap-001")]
    assert status.state == SnapshotState.READY
    assert status.image == build_snapshot_image_ref("snap-001")
    assert runtime.get_snapshot_status("snap-001") is None


def test_lifecycle_hooks_block_snapshot_preflight_and_commit() -> None:
    container = _container(commit=MagicMock())
    container.attrs["Config"]["Env"] = [
        "USER_ENV=value",
        'OPENSANDBOX_LIFECYCLE={"preStart":{"command":["true"]}}',
    ]
    runtime = DockerSnapshotRuntime(_docker_client(containers=[container]))

    with pytest.raises(SnapshotRuntimeUnsupportedError, match="lifecycle hooks"):
        runtime.preflight_create_snapshot("sbx-001")

    status = runtime.create_snapshot("snap-001", "sbx-001")
    assert status is not None
    assert status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_runtime_unsupported"
    assert "lifecycle hooks" in (status.message or "")
    container.commit.assert_not_called()


@pytest.mark.parametrize("config", [None, {}, {"Env": "OPENSANDBOX_LIFECYCLE={}"}])
def test_snapshot_requires_inspectable_container_environment(config) -> None:
    container = _container(commit=MagicMock())
    container.attrs["Config"] = config
    runtime = DockerSnapshotRuntime(_docker_client(containers=[container]))

    with pytest.raises(SnapshotRuntimePreflightError, match="Cannot verify lifecycle hooks"):
        runtime.preflight_create_snapshot("sbx-001")

    status = runtime.create_snapshot("snap-001", "sbx-001")
    assert status is not None and status.state == SnapshotState.FAILED
    container.commit.assert_not_called()


def test_create_snapshot_marks_failed_when_sandbox_container_missing() -> None:
    docker_client = _docker_client(containers=[])

    runtime = DockerSnapshotRuntime(docker_client)
    status = runtime.create_snapshot("snap-404", "sbx-missing")

    assert status is not None
    assert status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_runtime_failed"
    assert "DOCKER::SANDBOX_NOT_FOUND" in (status.message or "")


@pytest.mark.parametrize("error_type", [TimeoutError, ConnectTimeout])
def test_create_snapshot_marks_failed_without_inspecting_on_other_timeouts(
    error_type: type[Exception],
) -> None:
    timeout_seconds = 45

    def commit(*, repository: str, tag: str) -> None:
        raise error_type("timed out waiting for docker commit")

    container = _container(runtime="runc", commit=commit)
    docker_client = _docker_client(
        containers=[container],
        runtimes={"runc": {"path": "runc"}},
    )
    docker_client.api = SimpleNamespace(timeout=timeout_seconds)
    docker_client.images = SimpleNamespace(get=MagicMock())

    runtime = DockerSnapshotRuntime(docker_client)
    status = runtime.create_snapshot("snap-timeout", "sbx-001")

    assert status is not None
    assert status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_runtime_timeout"
    assert str(timeout_seconds) in (status.message or "")
    docker_client.images.get.assert_not_called()


@pytest.mark.parametrize(
    "lookup_error",
    [
        pytest.param(None, id="image-exists"),
        pytest.param(ImageNotFound("missing"), id="image-missing"),
        pytest.param(DockerException("daemon unavailable"), id="daemon-error"),
        pytest.param(ReadTimeout("image lookup timed out"), id="inspection-timeout"),
    ],
)
def test_create_snapshot_checks_image_once_after_commit_read_timeout(
    lookup_error: Exception | None,
) -> None:
    commit = MagicMock(side_effect=ReadTimeout("commit response timed out"))
    get_image = MagicMock(side_effect=lookup_error)
    docker_client = _docker_client(containers=[_container(runtime="runc", commit=commit)])
    docker_client.images = SimpleNamespace(get=get_image)

    result = DockerSnapshotRuntime(docker_client).create_snapshot("snap-timeout", "sbx-001")

    assert result is not None
    if lookup_error is None:
        assert result.state == SnapshotState.READY
        assert result.image == "opensandbox-snapshots:snap-timeout"
    else:
        assert result.state == SnapshotState.FAILED
        assert result.reason == "snapshot_runtime_timeout"
        assert "commit response timed out" in (result.message or "")
        assert result.image is None
    commit.assert_called_once_with(repository="opensandbox-snapshots", tag="snap-timeout")
    get_image.assert_called_once_with("opensandbox-snapshots:snap-timeout")


def test_create_snapshot_does_not_inspect_image_if_container_lookup_times_out() -> None:
    docker_client = _docker_client(containers=[])
    docker_client.containers.list = MagicMock(side_effect=ReadTimeout("container lookup timed out"))
    docker_client.images = SimpleNamespace(get=MagicMock())

    result = DockerSnapshotRuntime(docker_client).create_snapshot("snap-timeout", "sbx-001")

    assert result is not None
    assert result.state == SnapshotState.FAILED
    assert result.reason == "snapshot_runtime_timeout"
    docker_client.images.get.assert_not_called()


def test_delete_snapshot_removes_image() -> None:
    removed: list[str] = []
    docker_client = SimpleNamespace(
        images=SimpleNamespace(remove=lambda image: removed.append(image)),
    )

    runtime = DockerSnapshotRuntime(docker_client)
    runtime.delete_snapshot("snap-001", image="opensandbox-snapshots:snap-001")

    assert removed == ["opensandbox-snapshots:snap-001"]


def test_delete_snapshot_ignores_missing_image() -> None:
    def remove(*, image: str) -> None:
        raise ImageNotFound("missing")

    docker_client = SimpleNamespace(
        images=SimpleNamespace(remove=remove),
    )

    runtime = DockerSnapshotRuntime(docker_client)
    runtime.delete_snapshot("snap-001", image="opensandbox-snapshots:snap-001")


def test_delete_snapshot_raises_on_docker_error() -> None:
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
    commits: list[tuple[str, str]] = []

    def commit(*, repository: str, tag: str) -> None:
        commits.append((repository, tag))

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
    commits: list[tuple[str, str]] = []

    def commit(*, repository: str, tag: str) -> None:
        commits.append((repository, tag))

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

    assert commits == [("opensandbox-snapshots", "snap-ok")]
    assert status is not None
    assert status.state == SnapshotState.READY

def test_create_snapshot_aborts_when_diff_inspection_fails() -> None:
    commits: list[tuple[str, str]] = []

    def commit(*, repository: str, tag: str) -> None:
        commits.append((repository, tag))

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
    commits: list[tuple[str, str]] = []

    def commit(*, repository: str, tag: str) -> None:
        commits.append((repository, tag))

    # No container.diff and no api.diff → safety check cannot run.
    container = SimpleNamespace(
        attrs={"HostConfig": {"Runtime": "runc"}, "Config": {"Env": []}},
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


@pytest.mark.parametrize(
    ("lookup_error", "expected_state", "expected_reason"),
    [
        pytest.param(None, SnapshotState.READY, "snapshot_runtime_ready", id="image-exists"),
        pytest.param(
            ImageNotFound("missing"),
            SnapshotState.FAILED,
            "snapshot_runtime_timeout",
            id="image-missing",
        ),
    ],
)
def test_create_snapshot_releases_lifecycle_lock_before_read_timeout_image_check(
    lookup_error: Exception | None,
    expected_state: SnapshotState,
    expected_reason: str,
) -> None:
    raw_lock = threading.Lock()
    lock_events: list[tuple[str, str]] = []
    lock_held_during_commit: list[bool] = []
    lock_held_during_image_get: list[bool] = []

    @contextmanager
    def lifecycle_lock(sandbox_id: str):
        lock_events.append(("acquire", sandbox_id))
        with raw_lock:
            yield
        lock_events.append(("release", sandbox_id))

    def commit(*, repository: str, tag: str) -> None:
        del repository, tag
        lock_held_during_commit.append(raw_lock.locked())
        raise ReadTimeout("commit response timed out")

    def get_image(image_ref: str):
        del image_ref
        # Verify the real threading.Lock can be acquired immediately outside commit.
        acquired = raw_lock.acquire(blocking=False)
        if acquired:
            raw_lock.release()
        lock_held_during_image_get.append(not acquired)
        if lookup_error is not None:
            raise lookup_error
        return object()

    container = _container(runtime="runc", commit=commit)
    docker_client = _docker_client(containers=[container], runtimes={"runc": {"path": "runc"}})
    docker_client.images = SimpleNamespace(get=get_image)

    runtime = DockerSnapshotRuntime(docker_client, lifecycle_lock=lifecycle_lock)
    result = runtime.create_snapshot("snap-timeout", "sbx-001")

    assert result is not None
    assert result.state == expected_state
    assert result.reason == expected_reason
    assert lock_events == [("acquire", "sbx-001"), ("release", "sbx-001")]
    assert lock_held_during_commit == [True]
    assert lock_held_during_image_get == [False]


def test_preflight_create_snapshot_does_not_acquire_lifecycle_lock() -> None:
    lock_calls: list[str] = []
    raw_lock = threading.Lock()

    @contextmanager
    def lifecycle_lock(sandbox_id: str):
        lock_calls.append(sandbox_id)
        with raw_lock:
            yield

    container = _container(runtime="runc")
    docker_client = _docker_client(containers=[container], runtimes={"runc": {"path": "runc"}})
    runtime = DockerSnapshotRuntime(docker_client, lifecycle_lock=lifecycle_lock)

    # Holding the non-reentrant lock on the same thread proves preflight never acquires it.
    with raw_lock:
        runtime.preflight_create_snapshot("sbx-001")

    assert lock_calls == []


