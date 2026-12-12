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
from pathlib import Path
import tarfile
from threading import Event, Thread
from types import SimpleNamespace
from unittest.mock import MagicMock, patch
from docker.errors import ImageNotFound
from fastapi import HTTPException
import pytest

from opensandbox_server.config import AppConfig, RuntimeConfig
from opensandbox_server.services.constants import OPENSANDBOX_LIFECYCLE, SANDBOX_ID_LABEL
from opensandbox_server.services.docker import DockerSandboxService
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


@pytest.fixture(autouse=True)
def isolate_snapshot_freeze_files(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr("opensandbox_server.services.docker.snapshot_runtime.SNAPSHOT_FREEZE_DIR", tmp_path)


def _container(*, runtime: str | None = None, diff=None, commit=None, diff_error=None):
    attrs = {"HostConfig": {}}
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
    docker_client = _docker_client(
        containers=[container],
        runtimes={"runc": {"path": "runc"}},
    )

    runtime = DockerSnapshotRuntime(docker_client)
    status = runtime.create_snapshot("snap-001", "sbx-001")

    assert status is not None
    assert commits == [("opensandbox-snapshots", "snap-001")]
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

    def commit(*, repository: str, tag: str) -> None:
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


_STARTED_AT = "2026-12-07T06:30:10.512890123Z"
_CUR_TS = "2026-12-07T06:30:10.515000000Z"
_HOOKS_ENV = f'{OPENSANDBOX_LIFECYCLE}={{"preStart":{{"command":["true"]}}}}'
_HOOKS_TOML = b'version = 1\n\n[preStart]\ncommand = ["true"]\n'
_ISOLATION_LINE = f"{_CUR_TS} isolation: available=false isolator=none\n".encode()


def _cfg_log(raw_path: str, real_path: str | None = None, *, ts: str | None = None, docker_ts: str | None = None) -> bytes:
    raw_b64 = base64.b64encode(raw_path.encode()).decode("ascii")
    real_b64 = base64.b64encode((real_path or raw_path).encode()).decode("ascii")
    ts_part = f'"ts":"{ts}",' if ts is not None else ""
    prefix = f"{docker_ts} " if docker_ts is not None else ""
    return (
        f'{prefix}{{"level":"info",{ts_part}"msg":"lifecycle: persisted config '
        f'path_b64={raw_b64} real_path_b64={real_b64} path={raw_path}"}}\n'
    ).encode()


def _tar_bytes(name: str, content: bytes, mtime: int, *, sym_target: str | None = None, extra_member: bool = False) -> bytes:
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w") as tf:
        info = tarfile.TarInfo(name=name)
        info.mtime = mtime
        if sym_target is not None:
            info.type, info.linkname = tarfile.SYMTYPE, sym_target
            tf.addfile(info)
        else:
            info.size = len(content)
            tf.addfile(info, io.BytesIO(content))
        if extra_member:
            extra = tarfile.TarInfo(name="extra.toml")
            extra.size, extra.mtime = len(content), mtime
            tf.addfile(extra, io.BytesIO(content))
    return buf.getvalue()


def _lifecycle_harness(
    *,
    extra_env: list[str] | None = None,
    diff: list[dict[str, str]] | None = None,
    mounts: list[dict[str, str]] | None = None,
    host_config: dict | None = None,
    started_at: str | None = _STARTED_AT,
    paused: bool = False,
    logs=None,
    top_procs: list[list[str]] | None = None,
    stat_map: dict[str, dict] | None = None,
    archives: dict[str, tuple[bytes, int] | bytes] | None = None,
    events: list[str] | None = None,
    commit_error: Exception | None = None,
):
    commits: list[tuple[str, str, list[str] | None]] = []

    def commit(*, repository: str, tag: str, changes: list[str] | None = None, pause: bool = True) -> None:
        if events is not None:
            events.append(f"commit:pause={pause}")
        if commit_error is not None:
            raise commit_error
        commits.append((repository, tag, changes))

    container = _container(runtime="runc", diff=diff, commit=commit)
    if events is not None:
        diff_paths = container.diff
        container.diff = lambda: (events.append("diff"), diff_paths())[1]
    state = {"Running": True, "Paused": paused, "StartedAt": started_at}
    container.attrs.update(State=state, Config={"Env": [_HOOKS_ENV, *(extra_env or [])], "Labels": {SANDBOX_ID_LABEL: "sbx-001"}})
    container.pause = lambda: (events.append("pause") if events is not None else None, state.update(Paused=True))[-1]
    container.unpause = lambda: (events.append("unpause") if events is not None else None, state.update(Paused=False))[-1]
    container.attrs["Mounts"] = mounts or []
    container.attrs["HostConfig"].update(host_config or {})
    if logs is not None:
        container.logs = logs if callable(logs) else lambda **kwargs: (events.append("logs") if events is not None else None, iter(logs))[1]
    if top_procs is not None:
        container.top = lambda: {"Titles": ["PID", "CMD"], "Processes": top_procs}
    if stat_map is not None or archives is not None:
        def get_archive(path: str):
            if events is not None:
                events.append(f"get_archive:{path}")
            stat = (stat_map or {}).get(path, {"linkTarget": ""})
            if archives and path in archives:
                entry = archives[path]
                raw = entry if isinstance(entry, bytes) else _tar_bytes(path.rsplit("/", 1)[-1], entry[0], entry[1])
                return iter([raw[:32], raw[32:]]), stat
            return iter(()), stat

        container.get_archive = get_archive
    client = _docker_client(containers=[container], runtimes={"runc": {"path": "runc"}})
    return DockerSnapshotRuntime(client), commits


@pytest.mark.parametrize(
    ("extra_env", "diff"),
    [
        ([], [{"Path": "/root/.execd"}, {"Path": "/root/.execd/lifecycle.toml"}]),
        (["EXECD_LIFECYCLE_CONFIG=/etc/osb/lifecycle.toml"], [{"Path": "/etc/osb/lifecycle.toml"}]),
    ],
)
def test_snapshot_clears_lifecycle_env_for_minimal_stub_diff(extra_env, diff) -> None:
    runtime, commits = _lifecycle_harness(extra_env=extra_env, diff=diff, started_at=None)
    status = runtime.create_snapshot("snap-hooks", "sbx-001")
    assert status is not None and status.state == SnapshotState.READY
    assert commits == [("opensandbox-snapshots", "snap-hooks", [f"ENV {OPENSANDBOX_LIFECYCLE}="])]


_PRE_ENV = ["EXECD_BOOTSTRAP_PRE_SCRIPT=/opt/pre.sh"]
_PRE_FILE = "/etc/hooks/lifecycle.toml"
_ROOT_TOML = "/root/.execd/lifecycle.toml"


@pytest.mark.parametrize(
    "case_kwargs",
    [
        *(
            dict(diff=[{"Path": p}], logs=[f"{_CUR_TS} sourcing pre-script\n".encode()], top_procs=[["1", "bootstrap.sh"], ["7", "sleep 60"]])
            for p in ("/opt/opensandbox/.env", "/root/.execd", _ROOT_TOML, "/tmp/opensandbox-execd")
        ),
        dict(diff=[{"Path": "/opt/opensandbox/.env"}], host_config={"Tmpfs": {"/tmp": "rw,noexec"}}, logs=[f"{_CUR_TS} starting OpenSandbox Execd\n".encode()], top_procs=[["1", "bootstrap.sh"], ["8", "/opt/opensandbox/execd"]]),
        dict(diff=[{"Path": "/opt/opensandbox/.env"}], mounts=[{"Type": "bind", "Destination": "/tmp"}], logs=[f"{_CUR_TS} starting OpenSandbox Execd\n".encode()], top_procs=[["1", "bootstrap.sh"], ["8", "/opt/opensandbox/execd"]]),
        dict(paused=True, logs=[f"{_CUR_TS} rotated workload output\n".encode()]),
        dict(started_at="0001-01-01T00:00:00Z", logs=[_ISOLATION_LINE]),
        dict(logs=[b"isolation: available=false isolator=none\n"]),
        dict(diff=[{"Path": "/opt/opensandbox/.env"}], logs=[
            _cfg_log(_ROOT_TOML, ts="2026-12-07T06:30:10.100Z", docker_ts="2026-12-07T06:30:10.100500000Z"),
            b"2026-12-07T06:30:10.105000000Z isolation: available=false\n",
            b"2026-12-07T06:30:10.513000000Z starting OpenSandbox Execd\n",
        ]),
        *(
            dict(extra_env=_PRE_ENV, logs=[_cfg_log(_PRE_FILE, docker_ts=_CUR_TS)], **extra)
            for extra in (
                {}, {"archives": {}}, {"archives": {_PRE_FILE: (b"", 1796625010)}}, {"archives": {_PRE_FILE: (b"not = [valid", 1796625010)}},
                {"archives": {_PRE_FILE: (b'version = 1\n[preStart]\ncommand = ["false"]\n', 1796625010)}}, {"archives": {_PRE_FILE: (_HOOKS_TOML, 1796625009)}},
                {"stat_map": {_PRE_FILE: {"linkTarget": "/etc/o.toml"}}, "archives": {_PRE_FILE: (_HOOKS_TOML, 1796625010)}},
                {"archives": {_PRE_FILE: _tar_bytes("lifecycle.toml", _HOOKS_TOML, 1796625010, sym_target="/etc/o.toml")}},
                {"archives": {_PRE_FILE: _tar_bytes("../lifecycle.toml", _HOOKS_TOML, 1796625010)}},
                {"archives": {_PRE_FILE: _tar_bytes("lifecycle.toml", _HOOKS_TOML, 1796625010, extra_member=True)}},
            )
        ),
        dict(logs=[_ISOLATION_LINE], archives={}),
        dict(extra_env=["EXECD=/opt/execd-wrapper.sh"], logs=[_ISOLATION_LINE], archives={}),
        dict(extra_env=["EXECD=/opt/execd-wrapper.sh"], logs=[_ISOLATION_LINE], archives={_ROOT_TOML: (_HOOKS_TOML, 1796625010)}),
    ],
)
def test_snapshot_fails_closed_when_current_start_not_materialized(case_kwargs: dict) -> None:
    runtime, commits = _lifecycle_harness(**case_kwargs)
    with pytest.raises(SnapshotRuntimePreflightError, match="initializing lifecycle hooks"):
        runtime.preflight_create_snapshot("sbx-001")
    status = runtime.create_snapshot("snap-not-ready", "sbx-001")
    assert status is not None and status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_runtime_not_ready" and commits == []


def test_startup_log_inspection_passes_timestamps_and_floored_since() -> None:
    seen: list[dict] = []

    def logs(**kwargs):
        seen.append(kwargs)
        yield _ISOLATION_LINE

    runtime, commits = _lifecycle_harness(
        diff=[{"Path": "/opt/opensandbox/.env"}], logs=logs, archives={_ROOT_TOML: (_HOOKS_TOML, 1796625010)}
    )
    status = runtime.create_snapshot("snap-since", "sbx-001")
    assert status is not None and status.state == SnapshotState.READY
    assert seen == [{"stream": True, "follow": False, "timestamps": True, "since": 1796625010}]
    assert commits == [("opensandbox-snapshots", "snap-since", [f"ENV {OPENSANDBOX_LIFECYCLE}="])]


@pytest.mark.parametrize(
    "case_kwargs",
    [
        dict(
            diff=[{"Path": "/opt/opensandbox/.env"}],
            logs=[_ISOLATION_LINE + b"2026-12-07T06:30:11Z workload\n" * 300],
            top_procs=[["1", "bootstrap.sh"], ["8", "/opt/opensandbox/execd"]],
            archives={_ROOT_TOML: (_HOOKS_TOML, 1796625010)},
        ),
        dict(paused=True, diff=[{"Path": "/opt/opensandbox/.env"}], logs=[_ISOLATION_LINE], archives={_ROOT_TOML: (_HOOKS_TOML, 1796625010)}),
        dict(
            diff=[{"Path": _ROOT_TOML}],
            logs=[f"{_CUR_TS} execd: listening on 0.0.0.0:44772\n".encode()],
            top_procs=[["1", "bootstrap.sh"], ["15", "sleep infinity"]],
            archives={_ROOT_TOML: (_HOOKS_TOML, 1796625010)},
        ),
        dict(
            paused=True,
            logs=[b"x" * 70000 + b"\n", *(b"y" * 8191 + b"\n" for _ in range(64))]
            + [f"{_CUR_TS} isolation: avail".encode(), b"able=true isolator=bwrap\n"],
            archives={_ROOT_TOML: (_HOOKS_TOML, 1796625010)},
        ),
        dict(extra_env=["EXECD=/opt/execd-wrapper.sh"], diff=[{"Path": _ROOT_TOML}],
             logs=[_ISOLATION_LINE, _cfg_log(_ROOT_TOML, docker_ts=_CUR_TS)],
             archives={_ROOT_TOML: (_HOOKS_TOML, 1796625010)}),
        dict(
            extra_env=_PRE_ENV,
            diff=[{"Path": _PRE_FILE}],
            mounts=[{"Type": "volume", "Destination": "/mnt/data"}],
            logs=lambda p=_ISOLATION_LINE + _cfg_log("/etc/hooks/spoof.toml", docker_ts=_CUR_TS) + _cfg_log(_PRE_FILE, docker_ts=_CUR_TS): (
                p[i : i + 7] for i in range(0, len(p), 7)
            ),
            archives={_PRE_FILE: (_HOOKS_TOML, 1796625010)},
        ),
        dict(extra_env=["EXECD_LOG_FILE=/var/log/execd.log"], diff=[{"Path": _ROOT_TOML}, {"Path": "/var/log/execd.log"}],
            logs=[f"{_CUR_TS} OpenSandbox Execd\n".encode()],
            archives={
                "/var/log/execd.log": (_cfg_log(_ROOT_TOML, ts="2026-12-07T14:30:10.512+0800"), 1796625010),
                _ROOT_TOML: (_HOOKS_TOML, 1796625010),
            },
        ),
    ],
)
def test_snapshot_succeeds_and_clears_lifecycle_env_with_current_start_proof(case_kwargs) -> None:
    runtime, commits = _lifecycle_harness(**case_kwargs)
    runtime.preflight_create_snapshot("sbx-001")
    status = runtime.create_snapshot("snap-ready", "sbx-001")
    assert status is not None and status.state == SnapshotState.READY
    assert commits == [("opensandbox-snapshots", "snap-ready", [f"ENV {OPENSANDBOX_LIFECYCLE}="])]


@pytest.mark.parametrize(
    ("match", "case_kwargs"),
    [
        ("docker commit excludes", dict(mounts=[{"Type": "volume", "Destination": "/root/.execd"}], logs=[_ISOLATION_LINE])),
        ("docker commit excludes", dict(mounts=[{"Type": "bind", "Destination": "/root"}], logs=[_ISOLATION_LINE])),
        ("docker commit excludes", dict(extra_env=["EXECD_LIFECYCLE_CONFIG=/mnt/cfg/lifecycle.toml"], mounts=[{"Type": "volume", "Destination": "/mnt/cfg"}], logs=[_ISOLATION_LINE])),
        *(
            ("docker commit excludes", dict(extra_env=_PRE_ENV, mounts=m, host_config=hc, logs=[_cfg_log(raw, real, docker_ts=_CUR_TS)]))
            for m, hc, raw, real in [
                ([{"Type": "volume", "Destination": "/mnt/vol"}], {}, "/mnt/vol/lifecycle.toml", None),
                ([], {"Binds": ["/host:/mnt/home:rw"]}, "/mnt/home/.execd/lifecycle.toml", None),
                ([], {"Tmpfs": {"/tmp": "rw"}}, _ROOT_TOML, "/tmp/hooks/lifecycle.toml"),
                ([], {}, "/dev/shm/lifecycle.toml", None),
            ]
        ),
        ("EXECD_BOOTSTRAP_PRE_SCRIPT", dict(extra_env=_PRE_ENV, logs=[_ISOLATION_LINE])),
        ("EXECD_BOOTSTRAP_PRE_SCRIPT", dict(extra_env=["EXECD_BOOTSTRAP_PRE_SCRIPT=/mnt/scripts/pre.sh"], mounts=[{"Type": "bind", "Destination": "/mnt/scripts"}], logs=[_cfg_log(_PRE_FILE, docker_ts=_CUR_TS)])),
        ("EXECD_BOOTSTRAP_PRE_SCRIPT", dict(extra_env=_PRE_ENV, mounts=[{"Type": "bind", "Destination": "/mnt/scripts"}], logs=[_cfg_log(_PRE_FILE, docker_ts=_CUR_TS)], stat_map={"/opt/pre.sh": {"linkTarget": "/mnt/scripts/pre.sh"}})),
        ("docker commit excludes", dict(mounts=[{"Type": "volume", "Destination": "/mnt/hooks"}], logs=[_ISOLATION_LINE], stat_map={"/root/.execd": {"linkTarget": "/mnt/hooks"}})),
        ("docker commit excludes", dict(extra_env=_PRE_ENV, mounts=[{"Type": "volume", "Destination": "/mnt/vol"}], logs=[_cfg_log(_ROOT_TOML, docker_ts="2026-12-07T06:10:00.100000000Z"), _cfg_log("/mnt/vol/lifecycle.toml", docker_ts=_CUR_TS)])),
        ("docker commit excludes", dict(extra_env=[*_PRE_ENV, "EXECD_LOG_FILE=/var/log/execd.log"], diff=[{"Path": "/var/log/execd.log"}], mounts=[{"Type": "volume", "Destination": "/mnt/vol"}], logs=[f"{_CUR_TS} sourcing /opt/pre.sh\n".encode()], archives={"/var/log/execd.log": (_cfg_log(_ROOT_TOML, ts="2026-12-07T06:10:00.100Z") + _cfg_log("/mnt/vol/lifecycle.toml", ts="2026-12-07T06:30:11.050Z"), 1796625011)})),
        ("docker commit excludes", dict(extra_env=["EXECD=/mnt/scripts/execd-wrapper.sh"], mounts=[{"Type": "bind", "Destination": "/mnt/scripts"}], logs=[_cfg_log(_PRE_FILE, docker_ts=_CUR_TS)])),
    ],
)
def test_snapshot_rejects_unsupported_lifecycle_mount_configurations(match, case_kwargs) -> None:
    runtime, commits = _lifecycle_harness(**case_kwargs)
    with pytest.raises(SnapshotRuntimeUnsupportedError, match=match):
        runtime.preflight_create_snapshot("sbx-001")
    status = runtime.create_snapshot("snap-unsupported", "sbx-001")
    assert status is not None and status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_runtime_unsupported" and commits == []


@pytest.mark.parametrize(
    ("paused", "archives", "commit_error", "expected_state", "want_pause", "want_commit"),
    [
        (False, {_ROOT_TOML: (_HOOKS_TOML, 1796625010)}, None, SnapshotState.READY, True, True),
        (False, {}, None, SnapshotState.FAILED, True, False),
        (False, {_ROOT_TOML: (_HOOKS_TOML, 1796625010)}, TimeoutError("timed out"), SnapshotState.FAILED, True, True),
        (True, {_ROOT_TOML: (_HOOKS_TOML, 1796625010)}, None, SnapshotState.READY, False, True),
    ],
)
def test_snapshot_freezes_running_container_across_lifecycle_validation_and_commit(
    paused, archives, commit_error, expected_state, want_pause, want_commit
) -> None:
    events: list[str] = []
    runtime, commits = _lifecycle_harness(
        paused=paused, diff=[{"Path": _ROOT_TOML}], logs=[_cfg_log(_ROOT_TOML, docker_ts=_CUR_TS)],
        archives=archives, events=events, commit_error=commit_error,
    )
    status = runtime.create_snapshot("snap-freeze", "sbx-001")
    assert status is not None and status.state == expected_state
    if want_pause:
        assert events[0] == "pause" and events[-1] == "unpause"
        assert events.index("pause") < events.index("diff") < events.index("logs")
        archive_idx = [i for i, e in enumerate(events) if e.startswith("get_archive:")]
        assert archive_idx
        if want_commit:
            assert max(archive_idx) < events.index("commit:pause=False") < events.index("unpause")
        else:
            assert not any(e.startswith("commit:") for e in events) and commits == []
    else:
        assert "pause" not in events and "unpause" not in events and "commit:pause=True" in events


@pytest.mark.parametrize("owned,image_exists,thaw_fails", [(True, True, False), (True, False, False), (False, True, False), (True, True, True)])
def test_inspect_snapshot_thaws_only_owned_freeze(owned: bool, image_exists: bool, thaw_fails: bool) -> None:
    runtime, _ = _lifecycle_harness(
        paused=not owned, diff=[{"Path": _ROOT_TOML}], started_at=None,
        commit_error=None if image_exists else ReadTimeout("commit timed out"),
    )
    client = runtime._docker_client
    container = client.containers.list()[0]
    client.containers.get = {container.id: container}.__getitem__
    client.images = SimpleNamespace(get=MagicMock(side_effect=None if image_exists else ImageNotFound("missing")))
    marker = runtime._freeze_marker("snap-restart", "sbx-001")
    pause_container = container.pause

    def pause() -> None:
        assert marker.read_text(encoding="utf-8") == container.id
        pause_container()

    if owned:
        with patch.object(container, "pause", pause), patch.object(container, "unpause", side_effect=SystemExit), pytest.raises(SystemExit):
            runtime.create_snapshot("snap-restart", "sbx-001")
    if thaw_fails:
        container.unpause = MagicMock(side_effect=ReadTimeout("unpause timed out"))
        container.reload = lambda: None

    restarted = DockerSnapshotRuntime(client)
    status = restarted.inspect_snapshot("snap-restart", source_sandbox_id="sbx-001")

    assert status.state == (SnapshotState.READY if image_exists and not thaw_fails else SnapshotState.FAILED)
    assert container.attrs["State"]["Paused"] is (thaw_fails or not owned)
    assert marker.exists() is thaw_fails
    if thaw_fails:
        assert status.reason == "snapshot_recovery_failed"


@pytest.mark.parametrize("failure", ["retry", "applied", "persistent"])
def test_create_snapshot_reconciles_unpause_failure(failure: str) -> None:
    runtime, _ = _lifecycle_harness(diff=[{"Path": _ROOT_TOML}], started_at=None)
    client = runtime._docker_client
    container = client.containers.list()[0]
    daemon_state = container.attrs["State"]
    container.attrs["State"] = daemon_state.copy()
    container.reload = lambda: container.attrs["State"].update(daemon_state)
    thaw = container.unpause

    def unpause() -> None:
        first_attempt = container.unpause.call_count == 1
        if failure == "applied" or (failure == "retry" and not first_attempt):
            thaw()
        if first_attempt or failure == "persistent":
            raise ReadTimeout("unpause timed out")

    container.unpause = MagicMock(side_effect=unpause)
    status = runtime.create_snapshot("snap-thaw", "sbx-001")

    assert status is not None
    assert container.unpause.call_count == (1 if failure == "applied" else 2)
    assert daemon_state["Paused"] is (failure == "persistent")
    assert runtime._freeze_marker("snap-thaw", "sbx-001").exists() is (failure == "persistent")
    assert status.state == (SnapshotState.FAILED if failure == "persistent" else SnapshotState.READY)
    if failure == "persistent":
        assert "Failed to thaw sandbox" in (status.message or "")


@pytest.mark.parametrize(
    ("env_entry", "diff_paths", "mtime", "log_content"),
    [
        ("EXECD_LOG_FILE=/var/log/execd.log", [{"Path": "/opt/opensandbox/.env"}], 1796624000, _cfg_log(_ROOT_TOML, ts="2026-12-07T06:13:20.100Z")),
        (
            "OPENSANDBOX_LOG_OUTPUT=/var/log/execd.log",
            [{"Path": "/var/log/execd.log"}],
            1796625011,
            _cfg_log(_ROOT_TOML, ts="2026-12-07T06:13:20.100Z") + b'{"level":"warn","ts":"2026-12-07T06:30:11.010Z","msg":"qos: init mode is off"}\n',
        ),
        ("EXECD_LOG_FILE=/var/log/execd.log", [{"Path": "/opt/opensandbox/.env"}], 1796629000, _cfg_log(_ROOT_TOML, ts="2026-12-07T07:36:40.000Z")),
    ],
)
def test_snapshot_rejects_inherited_file_log_before_current_execd_load_config(
    env_entry, diff_paths, mtime, log_content
) -> None:
    runtime, commits = _lifecycle_harness(
        extra_env=[env_entry],
        diff=diff_paths,
        started_at="2026-12-07T06:30:10.500000000Z",
        logs=[f"{_CUR_TS} OpenSandbox Execd\n".encode()],
        archives={"/var/log/execd.log": (log_content, mtime)},
    )
    with pytest.raises(SnapshotRuntimePreflightError, match="initializing lifecycle hooks"):
        runtime.preflight_create_snapshot("sbx-001")
    status = runtime.create_snapshot("snap-stale-file-log", "sbx-001")
    assert status is not None and status.state == SnapshotState.FAILED
    assert status.reason == "snapshot_runtime_not_ready" and commits == []


@pytest.mark.parametrize("daemon_froze", [True, False])
def test_snapshot_reconciles_source_state_when_pause_times_out(daemon_froze: bool) -> None:
    events: list[str] = []
    runtime, commits = _lifecycle_harness(
        diff=[{"Path": _ROOT_TOML}], logs=[_cfg_log(_ROOT_TOML, docker_ts=_CUR_TS)],
        archives={_ROOT_TOML: (_HOOKS_TOML, 1796625010)}, events=events,
    )
    ctr = runtime._docker_client.containers.list()[0]
    daemon_state = {"Paused": False}
    ctr.pause = lambda: (events.append("pause_timeout"), daemon_state.update(Paused=daemon_froze), (_ for _ in ()).throw(ReadTimeout("pause timed out")))
    ctr.reload = lambda: (events.append("reload"), ctr.attrs["State"].update(Paused=daemon_state["Paused"]))
    ctr.unpause = lambda: (events.append("unpause"), daemon_state.update(Paused=False), ctr.attrs["State"].update(Paused=False))
    status = runtime.create_snapshot("snap-pause-timeout", "sbx-001")
    assert status is not None and status.state == SnapshotState.FAILED and status.reason == "snapshot_runtime_timeout"
    assert commits == [] and daemon_state["Paused"] is False and ctr.attrs["State"]["Paused"] is False
    assert events == (["pause_timeout", "reload", "unpause"] if daemon_froze else ["pause_timeout", "reload"])


def test_snapshot_freeze_serializes_with_resume_sandbox_and_competing_snapshots() -> None:
    events: list[str] = []
    in_commit, allow_commit = Event(), Event()
    runtime, _ = _lifecycle_harness(
        diff=[{"Path": _ROOT_TOML}], logs=[_cfg_log(_ROOT_TOML, docker_ts=_CUR_TS)],
        archives={_ROOT_TOML: (_HOOKS_TOML, 1796625010)}, events=events,
    )
    ctr = runtime._docker_client.containers.list()[0]
    ctr.attrs["Config"]["Labels"] = {SANDBOX_ID_LABEL: "sbx-serial"}
    runtime._docker_client.containers.get = lambda name: ctr
    orig_commit = ctr.commit

    def gated_commit(**kwargs):
        assert ctr.attrs["State"]["Paused"] is True
        if kwargs["tag"] == "snap-1":
            in_commit.set()
            assert allow_commit.wait(timeout=2)
            assert ctr.attrs["State"]["Paused"] is True
        return orig_commit(**kwargs)

    ctr.commit = gated_commit
    with patch("opensandbox_server.services.docker.docker_service.docker.from_env", return_value=runtime._docker_client):
        service = DockerSandboxService(config=AppConfig(runtime=RuntimeConfig(type="docker", execd_image="unused")))
    results: dict[str, object] = {}
    t1 = Thread(target=lambda: results.update(s1=runtime.create_snapshot("snap-1", "sbx-serial")))
    t1.start()
    assert in_commit.wait(timeout=2)
    tr = Thread(target=lambda: results.update(r=pytest.raises(HTTPException, service.resume_sandbox, "sbx-serial").value.status_code))
    t2 = Thread(target=lambda: results.update(s2=runtime.create_snapshot("snap-2", "sbx-serial")))
    tr.start()
    t2.start()
    Event().wait(0.03)
    assert tr.is_alive() and t2.is_alive() and "unpause" not in events
    allow_commit.set()
    for t in (t1, tr, t2):
        t.join(timeout=2)
    assert results["r"] == 409 and ctr.attrs["State"]["Paused"] is False
    assert results["s1"].state == SnapshotState.READY and results["s2"].state == SnapshotState.READY  # type: ignore[union-attr]
    assert events.count("commit:pause=False") == 2 and events.count("unpause") == 2
