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
"""Thin synchronous Python SDK transport and serialization contract E2E suite.

Language-agnostic runtime and full OpenAPI endpoint coverage lives in the
asynchronous Python E2E suite. This file verifies synchronous HTTP transport,
blocking SSE/watch iterators, sync session/command wrappers, and metadata
JSON Merge Patch serialization.
"""

from __future__ import annotations

import time
from datetime import timedelta

import pytest
from opensandbox import SandboxSync
from opensandbox.config.connection_sync import ConnectionConfigSync
from opensandbox.constants import DEFAULT_EXECD_PORT
from opensandbox.exceptions import SandboxApiException
from opensandbox.models.execd import (
    ExecutionComplete,
    ExecutionInit,
    OutputMessage,
    RunCommandOpts,
)
from opensandbox.models.execd_sync import ExecutionHandlersSync
from opensandbox.models.filesystem import WriteEntry
from opensandbox.models.sandboxes import SandboxImageSpec
from opensandbox.sync.services import WatchFilesystemSync

from tests.base_e2e_test import (
    TEST_API_KEY,
    TEST_DOMAIN,
    TEST_PROTOCOL,
    get_e2e_sandbox_resource,
    get_sandbox_image,
    is_secure_access_verifiable,
    should_use_server_proxy,
)
from tests.support.secure_access_assertions import assert_secure_access_sync


class TestSandboxE2ESync:
    """Thin synchronous SDK transport contract tests sharing a single sandbox."""

    sandbox: SandboxSync | None = None
    connection_config: ConnectionConfigSync | None = None
    _setup_done = False

    @pytest.fixture(scope="class", autouse=True)
    def _sandbox_lifecycle(self, request):
        request.cls._ensure_sandbox_created()
        try:
            yield
        finally:
            sandbox = request.cls.sandbox
            if sandbox is not None:
                try:
                    sandbox.kill()
                except Exception:
                    pass
                try:
                    sandbox.close()
                except Exception:
                    pass
            cfg = request.cls.connection_config
            if cfg is not None:
                cfg.close_transport_if_owned()
            request.cls.sandbox = None
            request.cls.connection_config = None
            request.cls._setup_done = False

    @classmethod
    def _ensure_sandbox_created(cls) -> None:
        if cls._setup_done:
            return
        # Leave transport unset so SandboxSync builds the default RetrySyncTransport
        # stack (resilient to transient kubectl port-forward connection resets).
        cls.connection_config = ConnectionConfigSync(
            domain=TEST_DOMAIN,
            api_key=TEST_API_KEY,
            request_timeout=timedelta(minutes=3),
            protocol=TEST_PROTOCOL,
            use_server_proxy=should_use_server_proxy(),
        )
        cls.sandbox = SandboxSync.create(
            image=SandboxImageSpec(get_sandbox_image()),
            resource=get_e2e_sandbox_resource(),
            connection_config=cls.connection_config,
            timeout=timedelta(minutes=5),
            ready_timeout=timedelta(seconds=60),
            metadata={"tag": "sync-e2e", "drop_me": "initial"},
            env={"E2E_TEST": "true", "EXECD_API_GRACE_SHUTDOWN": "3s"},
            health_check_polling_interval=timedelta(milliseconds=500),
            secure_access=is_secure_access_verifiable(),
        )
        cls._setup_done = True

    @pytest.mark.timeout(120)
    @pytest.mark.order(1)
    def test_01_sync_lifecycle_metadata_patch_and_connect(self) -> None:
        assert self.sandbox is not None
        assert self.connection_config is not None
        assert self.sandbox.is_healthy() is True

        info = self.sandbox.get_info()
        assert info.id == self.sandbox.id
        assert info.status.state in {"Running", "Allocated"}

        endpoint = self.sandbox.get_endpoint(DEFAULT_EXECD_PORT)
        assert endpoint.endpoint
        if is_secure_access_verifiable():
            assert_secure_access_sync(
                self.sandbox,
                protocol=TEST_PROTOCOL,
                expect_execd_token=True,
            )

        patched = self.sandbox.patch_metadata({"sync_key": "v1", "drop_me": None})
        assert patched.metadata == {"tag": "sync-e2e", "sync_key": "v1"}

        metrics = self.sandbox.get_metrics()
        assert metrics.cpu_count > 0
        assert metrics.memory_total_in_mib > 0

        renewed = self.sandbox.renew(timedelta(minutes=10))
        assert renewed.expires_at > info.created_at

        connected = SandboxSync.connect(
            sandbox_id=self.sandbox.id,
            connection_config=self.connection_config,
        )
        try:
            echo = connected.commands.run("printf 'sync-connect-ok'")
            assert echo.error is None
            assert "".join(m.text for m in echo.logs.stdout) == "sync-connect-ok"
        finally:
            connected.close()

    @pytest.mark.timeout(120)
    @pytest.mark.order(2)
    def test_02_sync_sse_commands_background_logs_and_session(self) -> None:
        assert self.sandbox is not None
        inits: list[ExecutionInit] = []
        stdout_msgs: list[OutputMessage] = []
        completes: list[ExecutionComplete] = []

        handlers = ExecutionHandlersSync(
            on_init=inits.append,
            on_stdout=stdout_msgs.append,
            on_execution_complete=completes.append,
        )
        result = self.sandbox.commands.run(
            "printf 'sync-stream-1\\nsync-stream-2\\n'",
            handlers=handlers,
        )
        assert result.error is None
        assert len(inits) == 1
        assert len(completes) == 1
        assert "sync-stream-1" in "".join(m.text for m in stdout_msgs)

        bg = self.sandbox.commands.run(
            "printf 'bg-sync-ok\\n'",
            opts=RunCommandOpts(background=True),
        )
        assert bg.id is not None
        deadline = time.monotonic() + 10.0
        while time.monotonic() < deadline:
            status = self.sandbox.commands.get_command_status(bg.id)
            if status.running is False:
                break
            time.sleep(0.1)
        logs = self.sandbox.commands.get_background_command_logs(bg.id)
        assert "bg-sync-ok" in logs.content

        session_id = self.sandbox.commands.create_session(working_directory="/tmp")
        try:
            self.sandbox.commands.run_in_session(
                session_id, "export SYNC_SESSION_VAR=persisted"
            )
            in_sess = self.sandbox.commands.run_in_session(
                session_id, 'printf "%s" "$SYNC_SESSION_VAR"'
            )
            assert in_sess.error is None
            assert "persisted" in in_sess.text
        finally:
            self.sandbox.commands.delete_session(session_id)

    @pytest.mark.timeout(120)
    @pytest.mark.order(3)
    def test_03_sync_filesystem_range_and_watch_stream(self) -> None:
        assert self.sandbox is not None
        work_dir = f"/tmp/sync-fs-{int(time.time() * 1000)}"
        file_path = f"{work_dir}/payload.txt"
        self.sandbox.files.create_directories([WriteEntry(path=work_dir, mode=755)])
        self.sandbox.files.write_files(
            [WriteEntry(path=file_path, data="0123456789", mode=644)]
        )

        partial = self.sandbox.files.read_bytes(
            file_path, range_header="bytes=2-5"
        )
        assert partial == b"2345"

        assert isinstance(self.sandbox.files, WatchFilesystemSync)
        watched_target = f"{work_dir}/event.txt"
        with self.sandbox.files.watch(work_dir) as watch:
            first = next(watch)
            assert first.type == "init"
            self.sandbox.files.write_file(watched_target, "hello")
            matched = False
            for event in watch:
                if event.path == watched_target and event.type in {"create", "write"}:
                    matched = True
                    break
            assert matched

        self.sandbox.files.delete_files([file_path, watched_target])
        self.sandbox.files.delete_directories([work_dir])

    @pytest.mark.timeout(60)
    @pytest.mark.order(4)
    def test_04_sync_x_request_id_passthrough_on_error(self) -> None:
        req_id = f"e2e-py-sync-{int(time.time() * 1000)}"
        cfg = ConnectionConfigSync(
            domain=TEST_DOMAIN,
            api_key=TEST_API_KEY,
            request_timeout=timedelta(seconds=30),
            protocol=TEST_PROTOCOL,
            headers={"X-Request-ID": req_id},
        )
        try:
            with pytest.raises(SandboxApiException) as exc_info:
                missing = SandboxSync.connect(
                    sandbox_id=f"missing-{req_id}", connection_config=cfg
                )
                try:
                    missing.get_info()
                finally:
                    missing.close()
            assert exc_info.value.request_id == req_id
        finally:
            cfg.close_transport_if_owned()
