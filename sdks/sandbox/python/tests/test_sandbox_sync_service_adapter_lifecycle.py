#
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
#
from __future__ import annotations

import threading

import httpx
import pytest

from opensandbox.config.connection_sync import ConnectionConfigSync
from opensandbox.exceptions import SandboxApiException
from opensandbox.models.sandboxes import SandboxEndpoint
from opensandbox.sync.adapters.sandboxes_adapter import SandboxesAdapterSync


def test_sync_get_sandbox_endpoint_logs_warning_and_not_error_on_failure(
    monkeypatch: pytest.MonkeyPatch, caplog: pytest.LogCaptureFixture
) -> None:
    def _boom(*, sandbox_id, port, client, use_server_proxy=False):
        raise RuntimeError("endpoint exploded")

    monkeypatch.setattr(
        "opensandbox.api.lifecycle.api.sandboxes.get_sandboxes_sandbox_id_endpoints_port.sync_detailed",
        _boom,
    )

    adapter = SandboxesAdapterSync(ConnectionConfigSync())

    with caplog.at_level(
        "WARNING", logger="opensandbox.sync.adapters.sandboxes_adapter"
    ):
        with pytest.raises(Exception) as exc_info:
            adapter.get_sandbox_endpoint("sbx-1", 8080)

    assert "endpoint exploded" in str(exc_info.value)
    assert not [r for r in caplog.records if r.levelname == "ERROR"]
    debug_messages = [
        r.getMessage() for r in caplog.records if r.levelname == "WARNING"
    ]
    assert any(
        "Failed to retrieve sandbox endpoint for sandbox sbx-1" in msg
        for msg in debug_messages
    )


def test_sync_resume_sandbox_logs_warning_and_not_error_on_failure(
    monkeypatch: pytest.MonkeyPatch, caplog: pytest.LogCaptureFixture
) -> None:
    def _boom(*, client, sandbox_id, body):
        from opensandbox.api.lifecycle.types import UNSET

        assert body is UNSET
        raise RuntimeError("resume exploded")

    monkeypatch.setattr(
        "opensandbox.api.lifecycle.api.sandboxes.post_sandboxes_sandbox_id_resume.sync_detailed",
        _boom,
    )

    adapter = SandboxesAdapterSync(ConnectionConfigSync())

    with caplog.at_level(
        "WARNING", logger="opensandbox.sync.adapters.sandboxes_adapter"
    ):
        with pytest.raises(Exception) as exc_info:
            adapter.resume_sandbox("sbx-2")

    assert "resume exploded" in str(exc_info.value)
    assert not [r for r in caplog.records if r.levelname == "ERROR"]
    debug_messages = [
        r.getMessage() for r in caplog.records if r.levelname == "WARNING"
    ]
    assert any(
        "Failed to resume sandbox sbx-2: resume exploded" in msg
        for msg in debug_messages
    )
    assert all(r.exc_info is None for r in caplog.records if r.levelname == "WARNING")


def test_sync_resume_sandbox_invalidates_cached_and_overlapping_endpoints() -> None:
    state_lock = threading.Lock()
    resumed = False
    resume_started = threading.Event()
    lookup_started = threading.Event()
    resume_finished = threading.Event()
    resume_wait_completed = threading.Event()
    lookup_wait_completed = threading.Event()
    handler_errors: list[str] = []
    get_count = 0

    def handle(request: httpx.Request) -> httpx.Response:
        nonlocal get_count, resumed
        if request.url.path.endswith("/sandboxes/sbx-1/endpoints/8080"):
            with state_lock:
                get_count += 1
                is_resumed = resumed
            endpoint = "resumed:8080" if is_resumed else "stale:8080"
            return httpx.Response(200, json={"endpoint": endpoint})
        if request.url.path.endswith("/sandboxes/sbx-1/endpoints/8081"):
            with state_lock:
                is_resumed = resumed
            if is_resumed:
                return httpx.Response(200, json={"endpoint": "resumed:8081"})
            if resume_started.is_set() and not lookup_started.is_set():
                lookup_started.set()
                if not resume_finished.wait(timeout=5):
                    handler_errors.append("lookup timed out waiting for resume")
                else:
                    lookup_wait_completed.set()
            return httpx.Response(200, json={"endpoint": "stale:8081"})
        if request.url.path.endswith("/sandboxes/sbx-2/endpoints/8080"):
            return httpx.Response(200, json={"endpoint": "other:8080"})
        if request.url.path.endswith("/sandboxes/sbx-1/resume"):
            resume_started.set()
            if not lookup_started.wait(timeout=5):
                handler_errors.append("resume timed out waiting for lookup")
            else:
                resume_wait_completed.set()
            with state_lock:
                resumed = True
            return httpx.Response(202)
        if request.url.path.endswith("/sandboxes/sbx-fail/resume"):
            return httpx.Response(500, json={"code": "Internal", "message": "boom"})
        handler_errors.append(f"unexpected request: {request.method} {request.url}")
        return httpx.Response(404)

    adapter = SandboxesAdapterSync(
        ConnectionConfigSync(
            domain="sandbox.test",
            protocol="http",
            transport=httpx.MockTransport(handle),
        )
    )
    try:
        assert adapter.get_sandbox_endpoint("sbx-1", 8080) == SandboxEndpoint(
            endpoint="stale:8080"
        )
        assert adapter.get_sandbox_endpoint("sbx-2", 8080) == SandboxEndpoint(
            endpoint="other:8080"
        )

        with pytest.raises(SandboxApiException):
            adapter.resume_sandbox("sbx-fail")
        assert adapter.get_sandbox_endpoint("sbx-1", 8080) == SandboxEndpoint(
            endpoint="stale:8080"
        )
        assert get_count == 1

        def run_resume() -> None:
            adapter.resume_sandbox("sbx-1")
            resume_finished.set()

        resume_thread = threading.Thread(target=run_resume)
        lookup_result: list[SandboxEndpoint] = []

        def run_lookup() -> None:
            lookup_result.append(adapter.get_sandbox_endpoint("sbx-1", 8081))

        lookup_thread = threading.Thread(target=run_lookup)
        resume_thread.start()
        assert resume_started.wait(timeout=5)
        lookup_thread.start()
        resume_thread.join(timeout=5)
        lookup_thread.join(timeout=5)
        assert not resume_thread.is_alive()
        assert not lookup_thread.is_alive()
        assert not handler_errors
        assert resume_wait_completed.is_set()
        assert lookup_wait_completed.is_set()
        assert lookup_result == [SandboxEndpoint(endpoint="stale:8081")]

        assert adapter.get_sandbox_endpoint("sbx-1", 8080) == SandboxEndpoint(
            endpoint="resumed:8080"
        )
        assert get_count == 2
        assert adapter.get_sandbox_endpoint("sbx-1", 8081) == SandboxEndpoint(
            endpoint="resumed:8081"
        )
        assert adapter.get_sandbox_endpoint("sbx-2", 8080) == SandboxEndpoint(
            endpoint="other:8080"
        )
    finally:
        lookup_started.set()
        resume_finished.set()
        adapter.close()
