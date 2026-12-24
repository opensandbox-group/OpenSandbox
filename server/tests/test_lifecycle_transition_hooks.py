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

"""Server orchestration of the OSEP-0020 transition hooks ``prePause``/``postResume``."""

import json
import os
from contextlib import contextmanager
from pathlib import Path
from types import SimpleNamespace
from typing import Any
from unittest.mock import MagicMock, patch

import httpx
import pytest
import yaml
from docker.errors import APIError
from fastapi import HTTPException, status
from fastapi.testclient import TestClient
from pydantic import ValidationError

from opensandbox_server.api.schema import (
    CreateSandboxRequest,
    Endpoint,
    ImageSpec,
    LifecycleHook,
    ResourceLimits,
    SandboxLifecycle,
    TransitionLifecycleHook,
)
from opensandbox_server.config import AppConfig, IngressConfig, RuntimeConfig, ServerConfig
from opensandbox_server.services import lifecycle_hooks
from opensandbox_server.services.constants import (
    DEFAULT_EXECD_PORT,
    OPENSANDBOX_LIFECYCLE,
    SANDBOX_EGRESS_AUTH_TOKEN_METADATA_KEY,
    SandboxErrorCodes,
)
from opensandbox_server.services.docker import DockerSandboxService
from opensandbox_server.services.docker.metadata import (
    DockerMetadataStore,
    UnreadableLifecycleConfig,
)
from opensandbox_server.services.helpers import apply_lifecycle_hooks

SANDBOX_ID = "sandbox-id"


def _app_config() -> AppConfig:
    return AppConfig(
        server=ServerConfig(),
        runtime=RuntimeConfig(type="docker", execd_image="ghcr.io/opensandbox/platform:latest"),
        ingress=IngressConfig(mode="direct"),
    )


def _lifecycle_container(
    container_id: str, *, running: bool, paused: bool, egress_expected: bool = False
) -> MagicMock:
    container = MagicMock()
    container.id = container_id
    labels = {SANDBOX_EGRESS_AUTH_TOKEN_METADATA_KEY: "egress-token"} if egress_expected else {}
    container.attrs = {
        "Config": {"Labels": labels},
        "State": {"Running": running, "Paused": paused},
    }
    return container


def _hook(policy: str | None = None, timeout: int | None = 30) -> dict[str, Any]:
    hook: dict[str, Any] = {"command": ["/opt/hooks/hook.sh"]}
    if policy is not None:
        hook["failurePolicy"] = policy
    if timeout is not None:
        hook["timeoutSeconds"] = timeout
    return hook


def _status(state: str) -> httpx.Response:
    return httpx.Response(200, json={"startup": {"state": state}})


def _run(exit_code: int | None = 0, *, stderr: str = "") -> httpx.Response:
    return httpx.Response(200, json={"executed": True, "exitCode": exit_code, "stderr": stderr})


def _not_configured() -> httpx.Response:
    return httpx.Response(200, json={"executed": False, "reason": "not_configured"})


def _hook_timeout() -> httpx.Response:
    return httpx.Response(
        504, json={"executed": False, "reason": "hook_timeout", "durationMs": 30000}
    )


def _fake_execd(
    monkeypatch: pytest.MonkeyPatch, answers: dict[str, list[httpx.Response | Exception]]
) -> SimpleNamespace:
    """Serve the execd lifecycle routes from canned ``answers`` and record their order.

    Each route's queue is consumed in call order; an unexpected call finds it empty.
    """
    monkeypatch.setattr(lifecycle_hooks, "STARTUP_POLL_INTERVAL_SECONDS", 0)
    execd = SimpleNamespace(calls=[], requests=[])

    def handler(request: httpx.Request) -> httpx.Response:
        if request.url.path == lifecycle_hooks.STATUS_PATH:
            route = "status"
            execd.calls.append(route)
        elif request.url.path == lifecycle_hooks.RUN_PATH:
            route = "run"
            execd.calls.append(f"run:{json.loads(request.content)['event']}")
        else:
            raise AssertionError(f"unexpected execd request: {request.method} {request.url.path}")
        execd.requests.append(request)
        answer = answers.get(route, []).pop(0)
        if isinstance(answer, Exception):
            raise answer
        return answer

    # A fresh client per call: the caller closes each one after its request.
    monkeypatch.setattr(
        lifecycle_hooks,
        "_client",
        lambda timeout: httpx.Client(transport=httpx.MockTransport(handler)),
    )
    return execd


class TestTransitionHookSchema:
    def test_failure_policy_defaults_to_abort(self):
        assert TransitionLifecycleHook(command=["true"]).failure_policy == "Abort"

    @pytest.mark.parametrize("timeout", [1, 300])
    def test_accepts_timeout_within_transition_range(self, timeout):
        hook = TransitionLifecycleHook(command=["true"], timeoutSeconds=timeout)

        assert hook.timeout_seconds == timeout

    @pytest.mark.parametrize("timeout", [0, 301, -1])
    def test_rejects_timeout_outside_transition_range(self, timeout):
        with pytest.raises(ValidationError):
            TransitionLifecycleHook(command=["true"], timeoutSeconds=timeout)

    def test_rejects_unknown_failure_policy(self):
        with pytest.raises(ValidationError):
            TransitionLifecycleHook(command=["true"], failurePolicy="Ignore")

    def test_lifecycle_exposes_transition_hooks(self):
        lifecycle = SandboxLifecycle.model_validate(
            {"prePause": _hook(), "postResume": _hook("Continue")}
        )

        assert lifecycle.pre_pause is not None
        assert lifecycle.post_resume is not None
        assert lifecycle.post_resume.failure_policy == "Continue"
        assert lifecycle.has_transition_hooks
        assert lifecycle.has_hooks

    def test_lifecycle_without_transition_hooks(self):
        assert not SandboxLifecycle(preStart=LifecycleHook(command=["true"])).has_transition_hooks


def test_env_transports_transition_hooks_without_failure_policy():
    """failurePolicy is the server's decision, so it must not reach the guest."""
    lifecycle = SandboxLifecycle.model_validate(
        {
            "preStart": {"command": ["/opt/hooks/restore.sh"]},
            "prePause": _hook("Continue"),
            "postResume": {"command": ["/opt/hooks/post-resume.sh"], "timeoutSeconds": 10},
        }
    )
    env: dict[str, str | None] = {}

    apply_lifecycle_hooks(env, lifecycle)

    assert json.loads(env[OPENSANDBOX_LIFECYCLE]) == {
        "preStart": {"command": ["/opt/hooks/restore.sh"]},
        "prePause": {"command": ["/opt/hooks/hook.sh"], "timeoutSeconds": 30},
        "postResume": {"command": ["/opt/hooks/post-resume.sh"], "timeoutSeconds": 10},
    }


class TestLifecycleMetadataStore:
    def test_lifecycle_survives_a_store_reconstruction(self, tmp_path):
        lifecycle = SandboxLifecycle.model_validate({"prePause": _hook("Continue")})
        DockerMetadataStore(root=tmp_path).set_lifecycle(SANDBOX_ID, lifecycle)

        restored = DockerMetadataStore(root=tmp_path).get_lifecycle(SANDBOX_ID)

        assert restored == lifecycle

    def test_get_lifecycle_returns_none_when_never_persisted(self, tmp_path):
        assert DockerMetadataStore(root=tmp_path).get_lifecycle(SANDBOX_ID) is None

    def test_delete_removes_persisted_lifecycle(self, tmp_path):
        store = DockerMetadataStore(root=tmp_path)
        store.set_lifecycle(SANDBOX_ID, SandboxLifecycle.model_validate({"postResume": _hook()}))

        store.delete(SANDBOX_ID)

        assert store.get_lifecycle(SANDBOX_ID) is None

    def test_set_lifecycle_raises_when_the_write_fails(self, tmp_path, monkeypatch):
        """A hook that is not persisted would silently never run; the caller must learn."""
        store = DockerMetadataStore(root=tmp_path)
        store.set_lifecycle(SANDBOX_ID, SandboxLifecycle.model_validate({"prePause": _hook()}))

        def failing_replace(self, target):
            raise PermissionError(f"{self} -> {target}")

        monkeypatch.setattr("pathlib.Path.replace", failing_replace)
        with pytest.raises(OSError):
            store.set_lifecycle(
                SANDBOX_ID, SandboxLifecycle.model_validate({"postResume": _hook()})
            )

    def test_fields_written_by_a_newer_server_are_ignored(self, tmp_path):
        """A server rollback must still find the hooks it knows how to run."""
        store = DockerMetadataStore(root=tmp_path)
        lifecycle = SandboxLifecycle.model_validate({"prePause": _hook()})
        store.set_lifecycle(SANDBOX_ID, lifecycle)
        path = tmp_path / "_lifecycle" / f"{SANDBOX_ID}.json"
        path.write_text(
            json.dumps({**json.loads(path.read_text()), "preTerminate": {"command": ["true"]}})
        )

        assert store.get_lifecycle(SANDBOX_ID) == lifecycle

    def test_unreadable_lifecycle_directory_raises_instead_of_looking_hook_free(self, tmp_path):
        if os.geteuid() == 0:
            pytest.skip("file permissions do not stop root")
        store = DockerMetadataStore(root=tmp_path)
        store.set_lifecycle(SANDBOX_ID, SandboxLifecycle.model_validate({"prePause": _hook()}))
        (tmp_path / "_lifecycle").chmod(0)
        try:
            with pytest.raises(UnreadableLifecycleConfig):
                store.get_lifecycle(SANDBOX_ID)
        finally:
            (tmp_path / "_lifecycle").chmod(0o700)

    @pytest.mark.parametrize(
        "content",
        ['{"prePause": ', '{"prePause": {"command": ["a"], "timeoutSeconds": 999}}'],
    )
    def test_unreadable_lifecycle_raises_instead_of_looking_hook_free(self, tmp_path, content):
        """A broken file must not pass for "no hooks": that would skip a hook the user declared."""
        (tmp_path / "_lifecycle").mkdir()
        (tmp_path / "_lifecycle" / f"{SANDBOX_ID}.json").write_text(content)

        with pytest.raises(UnreadableLifecycleConfig):
            DockerMetadataStore(root=tmp_path).get_lifecycle(SANDBOX_ID)

    def test_lifecycle_file_that_is_not_text_raises_instead_of_looking_hook_free(self, tmp_path):
        """A file that does not decode says no more about a declared hook than a broken one."""
        (tmp_path / "_lifecycle").mkdir()
        (tmp_path / "_lifecycle" / f"{SANDBOX_ID}.json").write_bytes(b"\xff\xfe")

        with pytest.raises(UnreadableLifecycleConfig):
            DockerMetadataStore(root=tmp_path).get_lifecycle(SANDBOX_ID)


class TestExecdLifecycleClient:
    def test_run_hook_posts_the_event_and_succeeds(self, monkeypatch):
        execd = _fake_execd(monkeypatch, {"run": [_run()]})
        endpoint = Endpoint(endpoint="10.0.0.5:44772", headers={"X-EXECD-ACCESS-TOKEN": "token"})

        assert lifecycle_hooks.run_transition_hook(endpoint, "prePause", 30) is None

        (request,) = execd.requests
        assert request.method == "POST"
        assert request.headers["X-EXECD-ACCESS-TOKEN"] == "token"
        assert json.loads(request.content) == {"event": "prePause"}

    def test_run_hook_timeout_covers_the_hook_timeout_plus_margin(self, monkeypatch):
        seen: list[httpx.Timeout] = []

        def factory(timeout: httpx.Timeout) -> httpx.Client:
            seen.append(timeout)
            return httpx.Client(transport=httpx.MockTransport(lambda request: _run()))

        monkeypatch.setattr(lifecycle_hooks, "_client", factory)

        lifecycle_hooks.run_transition_hook(Endpoint(endpoint="execd:44772"), "postResume", 45)

        (timeout,) = seen
        expected = 45 + lifecycle_hooks.HTTP_TIMEOUT_MARGIN_SECONDS
        assert (timeout.connect, timeout.read, timeout.write, timeout.pool) == (expected,) * 4

    @pytest.mark.parametrize(
        "answer, reason",
        [
            (_run(3), "hook_failed"),
            (
                httpx.Response(200, json={"executed": True, "error": "fork: no such file"}),
                "hook_failed",
            ),
            (_not_configured(), "not_configured"),
            (_hook_timeout(), "hook_timeout"),
            (httpx.Response(404, json={"code": "NOT_FOUND"}), "unsupported"),
            (httpx.ConnectError("connection refused"), "unreachable"),
        ],
    )
    def test_run_hook_failures(self, monkeypatch, answer, reason):
        _fake_execd(monkeypatch, {"run": [answer]})

        failure = lifecycle_hooks.run_transition_hook(
            Endpoint(endpoint="execd:44772"), "prePause", 30
        )

        assert failure is not None
        assert failure.reason == reason

    def test_run_hook_reports_exit_code_and_stderr_of_a_failed_hook(self, monkeypatch):
        _fake_execd(monkeypatch, {"run": [_run(7, stderr="disk full\n")]})

        failure = lifecycle_hooks.run_transition_hook(
            Endpoint(endpoint="execd:44772"), "prePause", 30
        )

        assert failure is not None
        assert "exit code 7" in failure.detail
        assert "disk full" in failure.detail

    @pytest.mark.parametrize(
        "states, budget, reason",
        [
            (["succeeded"], 5, None),
            (["running", "pending", "succeeded"], 5, None),
            (["failed"], 5, "startup_failed"),
            (["running"], 0, "startup_timeout"),
        ],
    )
    def test_wait_for_lifecycle_startup(self, monkeypatch, states, budget, reason):
        execd = _fake_execd(monkeypatch, {"status": [_status(state) for state in states]})

        failure = lifecycle_hooks.wait_for_lifecycle_startup(
            Endpoint(endpoint="execd:44772"), timeout_seconds=budget
        )

        assert (failure.reason if failure else None) == reason
        assert execd.calls == ["status"] * len(states)

    @pytest.mark.parametrize(
        "answer, reason",
        [
            (httpx.ConnectError("connection refused"), "unreachable"),
            (httpx.Response(404, json={}), "unsupported"),
        ],
    )
    def test_wait_for_lifecycle_startup_stops_when_status_is_unavailable(
        self, monkeypatch, answer, reason
    ):
        execd = _fake_execd(monkeypatch, {"status": [answer]})

        failure = lifecycle_hooks.wait_for_lifecycle_startup(
            Endpoint(endpoint="execd:44772"), timeout_seconds=5
        )

        assert failure is not None
        assert failure.reason == reason
        assert execd.calls == ["status"]

    def test_startup_wait_budget_follows_the_pre_start_timeout(self):
        default = SandboxLifecycle.model_validate({"postResume": _hook()})
        explicit = SandboxLifecycle.model_validate(
            {"preStart": {"command": ["true"], "timeoutSeconds": 600}, "postResume": _hook()}
        )
        margin = lifecycle_hooks.HTTP_TIMEOUT_MARGIN_SECONDS

        assert lifecycle_hooks.startup_wait_budget(default) == 60 + margin
        assert lifecycle_hooks.startup_wait_budget(explicit) == 600 + margin


@pytest.fixture
def service(monkeypatch, tmp_path) -> DockerSandboxService:
    monkeypatch.setattr(
        "opensandbox_server.services.docker.metadata.DEFAULT_STORE_DIR", tmp_path / "metadata"
    )
    return DockerSandboxService(config=_app_config())


def _patch_sandbox(service, *, paused: bool):
    """Stand in a main container and its egress sidecar; ``enter()`` swaps them into the service."""
    main = _lifecycle_container("main-id", running=True, paused=paused, egress_expected=True)
    sidecar = _lifecycle_container("sidecar-id", running=True, paused=paused)
    get_endpoint = MagicMock(return_value=Endpoint(endpoint="execd:44772"))

    @contextmanager
    def enter():
        with (
            patch.object(service, "_get_container_by_sandbox_id", return_value=main),
            patch.object(service, "_get_egress_sidecars", return_value=[sidecar]),
            patch.object(service, "get_endpoint", get_endpoint),
        ):
            yield

    return main, sidecar, get_endpoint, enter


class TestPauseRunsPrePauseHook:
    def test_hook_runs_before_the_container_freezes(self, service, monkeypatch):
        service._metadata_store.set_lifecycle(
            SANDBOX_ID, SandboxLifecycle.model_validate({"prePause": _hook()})
        )
        main, _, get_endpoint, enter = _patch_sandbox(service, paused=False)
        execd = _fake_execd(monkeypatch, {"run": [_run()]})
        main.pause.side_effect = lambda: execd.calls.append("main.pause")

        with enter():
            service.pause_sandbox(SANDBOX_ID)

        assert execd.calls == ["run:prePause", "main.pause"]
        get_endpoint.assert_called_once_with(
            SANDBOX_ID, DEFAULT_EXECD_PORT, resolve_internal=True, use_proxy_host=False
        )
        # A sandbox without a token gets no token header.
        assert "X-EXECD-ACCESS-TOKEN" not in execd.requests[0].headers

    def test_hook_traffic_follows_the_proxy_reachability_setting(self, service, monkeypatch):
        """The server proxy falls back to host-mapped ports when it cannot route to container IPs."""
        service._metadata_store.set_lifecycle(
            SANDBOX_ID, SandboxLifecycle.model_validate({"prePause": _hook()})
        )
        service.app_config.proxy.resolve_internal = False
        main, _, get_endpoint, enter = _patch_sandbox(service, paused=False)
        _fake_execd(monkeypatch, {"run": [_run()]})

        with enter():
            service.pause_sandbox(SANDBOX_ID)

        get_endpoint.assert_called_once_with(
            SANDBOX_ID, DEFAULT_EXECD_PORT, resolve_internal=False, use_proxy_host=True
        )

    def test_hook_requests_carry_the_execd_access_token_of_the_sandbox(self, service, monkeypatch):
        """execd demands the token on its lifecycle routes, and only the container env holds it."""
        service._metadata_store.set_lifecycle(
            SANDBOX_ID, SandboxLifecycle.model_validate({"prePause": _hook()})
        )
        main, _, get_endpoint, enter = _patch_sandbox(service, paused=False)
        main.attrs["Config"]["Env"] = [
            "PATH=/usr/bin",
            "EXECD_ACCESS_TOKEN",
            "EXECD_ACCESS_TOKEN=s3cret",
        ]
        get_endpoint.return_value = Endpoint(endpoint="execd:44772", headers={"X-Existing": "kept"})
        execd = _fake_execd(monkeypatch, {"run": [_run()]})

        with enter():
            service.pause_sandbox(SANDBOX_ID)

        (request,) = execd.requests
        assert request.headers["X-EXECD-ACCESS-TOKEN"] == "s3cret"
        assert request.headers["X-Existing"] == "kept"
        main.pause.assert_called_once_with()

    def test_sandbox_without_transition_hooks_never_calls_execd(self, service, monkeypatch):
        main, _, get_endpoint, enter = _patch_sandbox(service, paused=False)
        execd = _fake_execd(monkeypatch, {})

        with enter():
            service.pause_sandbox(SANDBOX_ID)

        main.pause.assert_called_once_with()
        assert execd.calls == []
        get_endpoint.assert_not_called()

    def test_failed_hook_aborts_the_pause_by_default(self, service, monkeypatch):
        service._metadata_store.set_lifecycle(
            SANDBOX_ID, SandboxLifecycle.model_validate({"prePause": _hook()})
        )
        main, sidecar, _, enter = _patch_sandbox(service, paused=False)
        _fake_execd(monkeypatch, {"run": [_run(7, stderr="disk full\n")]})

        with enter(), pytest.raises(HTTPException) as exc_info:
            service.pause_sandbox(SANDBOX_ID)

        assert exc_info.value.status_code == status.HTTP_409_CONFLICT
        assert exc_info.value.detail["code"] == SandboxErrorCodes.LIFECYCLE_PRE_PAUSE_ABORTED
        assert "exit code 7" in exc_info.value.detail["message"]
        assert "disk full" in exc_info.value.detail["message"]
        assert "remains running" in exc_info.value.detail["message"]
        main.pause.assert_not_called()
        sidecar.pause.assert_not_called()
        assert service._metadata_store.get_transition_time(SANDBOX_ID, "Paused") is None

    def test_continue_policy_pauses_after_a_failed_hook(self, service, monkeypatch):
        service._metadata_store.set_lifecycle(
            SANDBOX_ID, SandboxLifecycle.model_validate({"prePause": _hook("Continue")})
        )
        main, _, _, enter = _patch_sandbox(service, paused=False)
        _fake_execd(monkeypatch, {"run": [_run(7)]})

        with enter():
            service.pause_sandbox(SANDBOX_ID)

        main.pause.assert_called_once_with()

    @pytest.mark.parametrize(
        "answer",
        [
            _not_configured(),
            _hook_timeout(),
            httpx.Response(404, json={}),
            httpx.ConnectError("refused"),
        ],
    )
    def test_hook_that_cannot_complete_aborts_the_pause(self, service, monkeypatch, answer):
        service._metadata_store.set_lifecycle(
            SANDBOX_ID, SandboxLifecycle.model_validate({"prePause": _hook()})
        )
        main, _, _, enter = _patch_sandbox(service, paused=False)
        _fake_execd(monkeypatch, {"run": [answer]})

        with enter(), pytest.raises(HTTPException) as exc_info:
            service.pause_sandbox(SANDBOX_ID)

        assert exc_info.value.status_code == status.HTTP_409_CONFLICT
        assert exc_info.value.detail["code"] == SandboxErrorCodes.LIFECYCLE_PRE_PAUSE_ABORTED
        main.pause.assert_not_called()

    @pytest.mark.parametrize("policy", ["Abort", "Continue"])
    def test_unresolvable_execd_endpoint(self, service, monkeypatch, policy):
        service._metadata_store.set_lifecycle(
            SANDBOX_ID, SandboxLifecycle.model_validate({"prePause": _hook(policy)})
        )
        main, _, get_endpoint, enter = _patch_sandbox(service, paused=False)
        get_endpoint.side_effect = HTTPException(
            status_code=500,
            detail={
                "code": SandboxErrorCodes.NETWORK_MODE_ENDPOINT_UNAVAILABLE,
                "message": "no route",
            },
        )
        execd = _fake_execd(monkeypatch, {})

        if policy == "Continue":
            with enter():
                service.pause_sandbox(SANDBOX_ID)
            main.pause.assert_called_once_with()
            return
        with enter(), pytest.raises(HTTPException) as exc_info:
            service.pause_sandbox(SANDBOX_ID)
        assert exc_info.value.status_code == status.HTTP_409_CONFLICT
        assert exc_info.value.detail["code"] == SandboxErrorCodes.LIFECYCLE_PRE_PAUSE_ABORTED
        main.pause.assert_not_called()
        assert execd.calls == []


class TestResumeRunsPostResumeHook:
    def test_hook_runs_after_the_unpause_once_startup_succeeded(self, service, monkeypatch):
        service._metadata_store.set_lifecycle(
            SANDBOX_ID, SandboxLifecycle.model_validate({"postResume": _hook()})
        )
        main, sidecar, get_endpoint, enter = _patch_sandbox(service, paused=True)
        execd = _fake_execd(monkeypatch, {"status": [_status("succeeded")], "run": [_run()]})
        sidecar.unpause.side_effect = lambda: execd.calls.append("sidecar.unpause")
        main.unpause.side_effect = lambda: execd.calls.append("main.unpause")

        with enter():
            service.resume_sandbox(SANDBOX_ID)

        assert execd.calls == ["sidecar.unpause", "main.unpause", "status", "run:postResume"]
        get_endpoint.assert_called_once_with(
            SANDBOX_ID, DEFAULT_EXECD_PORT, resolve_internal=True, use_proxy_host=False
        )
        assert service._metadata_store.get_transition_time(SANDBOX_ID, "Running") is not None

    def test_sandbox_without_transition_hooks_never_calls_execd(self, service, monkeypatch):
        main, _, get_endpoint, enter = _patch_sandbox(service, paused=True)
        execd = _fake_execd(monkeypatch, {})

        with enter():
            service.resume_sandbox(SANDBOX_ID)

        main.unpause.assert_called_once_with()
        assert execd.calls == []
        get_endpoint.assert_not_called()

    def test_resume_waits_for_a_running_pre_start_hook(self, service, monkeypatch):
        """A sandbox paused while preStart still ran finishes preStart before postResume (R14)."""
        service._metadata_store.set_lifecycle(
            SANDBOX_ID, SandboxLifecycle.model_validate({"postResume": _hook()})
        )
        _, _, _, enter = _patch_sandbox(service, paused=True)
        execd = _fake_execd(
            monkeypatch,
            {
                "status": [_status("running"), _status("pending"), _status("succeeded")],
                "run": [_run()],
            },
        )

        with enter():
            service.resume_sandbox(SANDBOX_ID)

        assert execd.calls == ["status", "status", "status", "run:postResume"]

    @pytest.mark.parametrize(
        "startup",
        [_status("failed"), httpx.ConnectError("refused"), httpx.Response(404, json={})],
        ids=str,
    )
    def test_startup_not_succeeded_rolls_back_to_paused(self, service, monkeypatch, startup):
        service._metadata_store.set_lifecycle(
            SANDBOX_ID, SandboxLifecycle.model_validate({"postResume": _hook()})
        )
        main, sidecar, _, enter = _patch_sandbox(service, paused=True)
        execd = _fake_execd(monkeypatch, {"status": [startup]})

        with enter(), pytest.raises(HTTPException) as exc_info:
            service.resume_sandbox(SANDBOX_ID)

        assert exc_info.value.status_code == status.HTTP_409_CONFLICT
        assert exc_info.value.detail["code"] == SandboxErrorCodes.LIFECYCLE_POST_RESUME_ABORTED
        assert "remains paused" in exc_info.value.detail["message"]
        assert execd.calls == ["status"]
        main.pause.assert_called_once_with()
        sidecar.pause.assert_called_once_with()
        assert service._metadata_store.get_transition_time(SANDBOX_ID, "Paused") is not None
        assert service._metadata_store.get_transition_time(SANDBOX_ID, "Running") is None

    def test_failed_hook_rolls_back_to_paused(self, service, monkeypatch):
        service._metadata_store.set_lifecycle(
            SANDBOX_ID, SandboxLifecycle.model_validate({"postResume": _hook()})
        )
        main, sidecar, _, enter = _patch_sandbox(service, paused=True)
        execd = _fake_execd(
            monkeypatch,
            {"status": [_status("succeeded")], "run": [_run(2, stderr="restore failed")]},
        )
        main.pause.side_effect = lambda: execd.calls.append("main.pause")

        with enter(), pytest.raises(HTTPException) as exc_info:
            service.resume_sandbox(SANDBOX_ID)

        assert execd.calls == ["status", "run:postResume", "main.pause"]
        assert exc_info.value.detail["code"] == SandboxErrorCodes.LIFECYCLE_POST_RESUME_ABORTED
        assert "restore failed" in exc_info.value.detail["message"]
        sidecar.pause.assert_called_once_with()
        assert service._metadata_store.get_transition_time(SANDBOX_ID, "Paused") is not None
        assert service._metadata_store.get_transition_time(SANDBOX_ID, "Running") is None

    def test_continue_policy_resumes_after_a_failed_hook(self, service, monkeypatch):
        service._metadata_store.set_lifecycle(
            SANDBOX_ID, SandboxLifecycle.model_validate({"postResume": _hook("Continue")})
        )
        main, sidecar, _, enter = _patch_sandbox(service, paused=True)
        _fake_execd(monkeypatch, {"status": [_status("succeeded")], "run": [_run(2)]})

        with enter():
            service.resume_sandbox(SANDBOX_ID)

        main.pause.assert_not_called()
        sidecar.pause.assert_not_called()
        assert service._metadata_store.get_transition_time(SANDBOX_ID, "Running") is not None

    def test_failed_rollback_reports_a_running_sandbox(self, service, monkeypatch):
        service._metadata_store.set_lifecycle(
            SANDBOX_ID, SandboxLifecycle.model_validate({"postResume": _hook()})
        )
        main, _, _, enter = _patch_sandbox(service, paused=True)
        _fake_execd(monkeypatch, {"status": [_status("succeeded")], "run": [_run(2)]})
        main.pause.side_effect = APIError("pause refused")

        with enter(), pytest.raises(HTTPException) as exc_info:
            service.resume_sandbox(SANDBOX_ID)

        assert exc_info.value.status_code == status.HTTP_500_INTERNAL_SERVER_ERROR
        assert exc_info.value.detail["code"] == SandboxErrorCodes.SANDBOX_RESUME_FAILED
        assert "rollback to paused failed" in exc_info.value.detail["message"]
        assert service._metadata_store.get_transition_time(SANDBOX_ID, "Running") is not None

    def test_failed_sidecar_repause_falls_back_to_running(self, service, monkeypatch):
        """A frozen main container behind a running sidecar is not a state to report as Paused."""
        service._metadata_store.set_lifecycle(
            SANDBOX_ID, SandboxLifecycle.model_validate({"postResume": _hook()})
        )
        main, sidecar, _, enter = _patch_sandbox(service, paused=True)
        _fake_execd(monkeypatch, {"status": [_status("succeeded")], "run": [_run(2)]})
        sidecar.pause.side_effect = APIError("sidecar pause refused")

        with enter(), pytest.raises(HTTPException) as exc_info:
            service.resume_sandbox(SANDBOX_ID)

        assert exc_info.value.status_code == status.HTTP_500_INTERNAL_SERVER_ERROR
        assert exc_info.value.detail["code"] == SandboxErrorCodes.SANDBOX_RESUME_FAILED
        assert "sidecar pause refused" in exc_info.value.detail["message"]
        assert main.unpause.call_count == 2  # the resume, then the fallback to running
        assert service._metadata_store.get_transition_time(SANDBOX_ID, "Running") is not None

    def test_continue_policy_skips_the_hook_when_startup_did_not_succeed(
        self, service, monkeypatch
    ):
        service._metadata_store.set_lifecycle(
            SANDBOX_ID, SandboxLifecycle.model_validate({"postResume": _hook("Continue")})
        )
        main, _, _, enter = _patch_sandbox(service, paused=True)
        execd = _fake_execd(monkeypatch, {"status": [_status("failed")]})

        with enter():
            service.resume_sandbox(SANDBOX_ID)

        assert execd.calls == ["status"]
        main.pause.assert_not_called()
        assert service._metadata_store.get_transition_time(SANDBOX_ID, "Running") is not None


@pytest.mark.parametrize("content", [b"{truncated", b"\xff\xfe"])
@pytest.mark.parametrize("paused", [False, True])
def test_unreadable_lifecycle_config_aborts_the_transition(service, monkeypatch, paused, content):
    """Whether a hook was declared is unknown, so no transition may guess and skip it."""
    service._metadata_store.set_lifecycle(
        SANDBOX_ID, SandboxLifecycle.model_validate({"prePause": _hook(), "postResume": _hook()})
    )
    (service._metadata_store._root / "_lifecycle" / f"{SANDBOX_ID}.json").write_bytes(content)
    main, sidecar, _, enter = _patch_sandbox(service, paused=paused)
    execd = _fake_execd(monkeypatch, {})

    with enter(), pytest.raises(HTTPException) as exc_info:
        if paused:
            service.resume_sandbox(SANDBOX_ID)
        else:
            service.pause_sandbox(SANDBOX_ID)

    assert exc_info.value.status_code == status.HTTP_409_CONFLICT
    expected = (
        SandboxErrorCodes.LIFECYCLE_POST_RESUME_ABORTED
        if paused
        else SandboxErrorCodes.LIFECYCLE_PRE_PAUSE_ABORTED
    )
    assert exc_info.value.detail["code"] == expected
    assert "config_unavailable" in exc_info.value.detail["message"]
    assert execd.calls == []
    if paused:
        main.pause.assert_called_once_with()
        sidecar.pause.assert_called_once_with()
    else:
        main.pause.assert_not_called()


class TestCreatePersistsTransitionHooks:
    @pytest.mark.asyncio
    @patch("opensandbox_server.services.docker.docker_service.docker")
    async def test_create_persists_the_lifecycle_for_pause_and_resume(self, mock_docker, service):
        mock_client = MagicMock()
        mock_client.containers.list.return_value = []
        mock_client.api.create_host_config.return_value = {}
        mock_client.api.create_container.return_value = {"Id": "cid"}
        mock_client.containers.get.return_value = MagicMock()
        mock_docker.from_env.return_value = mock_client
        lifecycle = SandboxLifecycle.model_validate(
            {"preStart": {"command": ["/opt/hooks/restore.sh"]}, "postResume": _hook("Continue")}
        )

        with (
            patch.object(service, "_ensure_image_available"),
            patch.object(service, "_prepare_sandbox_runtime"),
            patch(
                "opensandbox_server.services.docker.docker_service.allocate_port_bindings",
                return_value={"44772": ("0.0.0.0", 40001), "8080": ("0.0.0.0", 40002)},
            ),
        ):
            response = await service.create_sandbox(
                CreateSandboxRequest(
                    image=ImageSpec(uri="python:3.11"),
                    timeout=120,
                    resourceLimits=ResourceLimits(root={}),
                    env={},
                    metadata={},
                    entrypoint=["python"],
                    lifecycle=lifecycle,
                )
            )

        assert service._metadata_store.get_lifecycle(response.id) == lifecycle

    def test_sandboxes_without_transition_hooks_write_no_lifecycle_file(self, service):
        service._persist_lifecycle(
            SANDBOX_ID, SandboxLifecycle(preStart=LifecycleHook(command=["true"]))
        )

        assert service._metadata_store.get_lifecycle(SANDBOX_ID) is None

    def test_unwritable_store_fails_instead_of_losing_the_hook(self, service, tmp_path):
        (tmp_path / "occupied").write_text("not a directory")
        service._metadata_store = DockerMetadataStore(root=tmp_path / "occupied")

        with pytest.raises(HTTPException) as exc_info:
            service._persist_lifecycle(
                SANDBOX_ID, SandboxLifecycle.model_validate({"prePause": _hook()})
            )

        assert exc_info.value.status_code == status.HTTP_500_INTERNAL_SERVER_ERROR
        assert "lifecycle" in exc_info.value.detail["message"].lower()


def test_spec_and_server_agree_on_transition_hooks(client: TestClient) -> None:
    """SDKs are generated from the spec while the server validates with Pydantic; keep both equal."""
    spec_path = Path(__file__).resolve().parents[2] / "specs" / "sandbox-lifecycle.yml"
    spec = yaml.safe_load(spec_path.read_text())["components"]["schemas"]
    live = client.get("/openapi.json").json()["components"]["schemas"]

    for field in ("prePause", "postResume"):
        assert (
            spec["SandboxLifecycle"]["properties"][field]["$ref"]
            == "#/components/schemas/TransitionLifecycleHook"
        )
        live_ref = live["SandboxLifecycle"]["properties"][field]["anyOf"][0]["$ref"]
        assert live_ref == "#/components/schemas/TransitionLifecycleHook"

    spec_hook = spec["TransitionLifecycleHook"]
    live_hook = live["TransitionLifecycleHook"]
    assert spec_hook["required"] == live_hook["required"] == ["command"]
    assert (
        spec_hook["properties"]["failurePolicy"]["enum"]
        == live_hook["properties"]["failurePolicy"]["enum"]
    )
    assert (
        spec_hook["properties"]["failurePolicy"]["default"]
        == live_hook["properties"]["failurePolicy"]["default"]
    )
    spec_timeout = spec_hook["properties"]["timeoutSeconds"]
    live_timeout = live_hook["properties"]["timeoutSeconds"]["anyOf"][0]
    assert (spec_timeout["minimum"], spec_timeout["maximum"]) == (
        live_timeout["minimum"],
        live_timeout["maximum"],
    )
