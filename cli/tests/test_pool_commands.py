# Copyright 2026 The OpenSandbox Authors.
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

import json
from datetime import timedelta
from pathlib import Path
from typing import Any
from unittest.mock import patch

import httpx
import pytest
import yaml
from click.testing import CliRunner
from opensandbox.config.connection_sync import ConnectionConfigSync

from opensandbox_cli.client import ClientContext
from opensandbox_cli.main import cli


@pytest.fixture()
def runner() -> CliRunner:
    return CliRunner()


def _sample_pool(
    name: str = "py-pool",
    *,
    buffer_min: int = 1,
    buffer_max: int = 3,
    pool_min: int = 0,
    pool_max: int = 10,
    with_status: bool = True,
) -> dict[str, Any]:
    payload: dict[str, Any] = {
        "name": name,
        "capacitySpec": {
            "bufferMax": buffer_max,
            "bufferMin": buffer_min,
            "poolMax": pool_max,
            "poolMin": pool_min,
        },
        "createdAt": "2026-01-02T03:04:05Z",
    }
    if with_status:
        payload["status"] = {
            "total": 2,
            "allocated": 1,
            "available": 1,
            "revision": "rev-1",
        }
    return payload


def _invoke_with_transport(
    runner: CliRunner,
    args: list[str],
    handler,
    *,
    api_key: str = "secret-api-key",
    domain: str = "api.sandbox.local:8443",
    protocol: str = "https",
    request_timeout: int = 45,
    extra_headers: dict[str, str] | None = None,
    input_text: str | None = None,
):
    resolved = {
        "api_key": api_key,
        "domain": domain,
        "protocol": protocol,
        "request_timeout": request_timeout,
        "use_server_proxy": False,
        "color": False,
        "default_image": None,
        "default_timeout": None,
    }
    transport = httpx.MockTransport(handler)
    conn = ConnectionConfigSync(
        api_key=api_key,
        domain=domain,
        protocol=protocol,
        request_timeout=timedelta(seconds=request_timeout),
        headers=dict(extra_headers or {}),
        transport=transport,
    )
    ctx = ClientContext(
        resolved_config=resolved,
        config_path=Path("/tmp/mock-config.toml"),
        cli_overrides={},
    )
    ctx._connection_config = conn

    with patch("opensandbox_cli.main.resolve_config", return_value=resolved), patch(
        "opensandbox_cli.main.ClientContext", return_value=ctx
    ):
        return runner.invoke(cli, args, input=input_text)


class TestPoolHelp:
    def test_root_and_pool_help(self, runner: CliRunner) -> None:
        root = runner.invoke(cli, ["--help"])
        assert root.exit_code == 0
        assert "pool" in root.output

        pool_help = runner.invoke(cli, ["pool", "--help"])
        assert pool_help.exit_code == 0
        for sub in ("list", "get", "create", "update", "delete"):
            assert sub in pool_help.output


class TestPoolListAndGet:
    def test_list_sends_auth_header_and_formats_outputs(
        self, runner: CliRunner
    ) -> None:
        captured: list[httpx.Request] = []

        def handler(request: httpx.Request) -> httpx.Response:
            captured.append(request)
            assert request.method == "GET"
            assert str(request.url) == "https://api.sandbox.local:8443/v1/pools"
            assert request.headers["OPEN-SANDBOX-API-KEY"] == "secret-api-key"
            assert request.headers["X-Custom"] == "trace-1"
            assert request.extensions["timeout"]["read"] == 45.0
            return httpx.Response(
                200, json={"items": [_sample_pool("pool-a"), _sample_pool("pool-b", with_status=False)]}
            )

        json_res = _invoke_with_transport(
            runner,
            ["pool", "list", "-o", "json"],
            handler,
            extra_headers={"X-Custom": "trace-1"},
        )
        assert json_res.exit_code == 0, json_res.output
        data = json.loads(json_res.stdout)
        assert [p["name"] for p in data["items"]] == ["pool-a", "pool-b"]
        assert data["items"][0]["capacitySpec"]["bufferMax"] == 3

        table_res = _invoke_with_transport(
            runner,
            ["pool", "list", "-o", "table"],
            handler,
            extra_headers={"X-Custom": "trace-1"},
        )
        assert table_res.exit_code == 0
        assert "pool-a" in table_res.stdout
        assert "1/3" in table_res.stdout

        yaml_res = _invoke_with_transport(
            runner,
            ["pool", "list", "-o", "yaml"],
            handler,
            extra_headers={"X-Custom": "trace-1"},
        )
        assert yaml_res.exit_code == 0
        assert yaml.safe_load(yaml_res.stdout)["items"][0]["name"] == "pool-a"
        assert len(captured) == 3

    @pytest.mark.parametrize("fmt", ["json", "yaml", "table"])
    def test_list_empty_pools(self, runner: CliRunner, fmt: str) -> None:
        def handler(_request: httpx.Request) -> httpx.Response:
            return httpx.Response(200, json={"items": []})

        res = _invoke_with_transport(runner, ["pool", "list", "-o", fmt], handler)
        assert res.exit_code == 0
        if fmt == "json":
            assert json.loads(res.stdout) == {"items": []}
        elif fmt == "yaml":
            assert yaml.safe_load(res.stdout) == {"items": []}
        else:
            assert "No pools found." in res.stdout

    def test_get_url_encodes_pool_name(self, runner: CliRunner) -> None:
        seen_paths: list[str] = []

        def handler(request: httpx.Request) -> httpx.Response:
            seen_paths.append(request.url.raw_path.decode("ascii"))
            return httpx.Response(200, json=_sample_pool("pool:v1?tag=a"))

        res = _invoke_with_transport(
            runner, ["pool", "get", "pool:v1?tag=a", "-o", "json"], handler
        )
        assert res.exit_code == 0, res.output
        assert seen_paths == ["/v1/pools/pool%3Av1%3Ftag%3Da"]
        assert json.loads(res.stdout)["name"] == "pool:v1?tag=a"

    @pytest.mark.parametrize(
        "bad_name",
        [
            "",
            "   ",
            ".",
            "..",
            "../admin",
            "foo/bar",
            "foo\\bar",
            "bad name",
            "bad\x00name",
        ],
    )
    def test_rejects_unsafe_pool_names_before_http_call(
        self, runner: CliRunner, bad_name: str
    ) -> None:
        called = False

        def handler(_request: httpx.Request) -> httpx.Response:
            nonlocal called
            called = True
            return httpx.Response(200, json=_sample_pool())

        for subcmd_args in (
            ["pool", "get", bad_name],
            ["pool", "delete", bad_name],
            [
                "pool",
                "update",
                bad_name,
                "--buffer-min",
                "0",
                "--buffer-max",
                "1",
                "--pool-min",
                "0",
                "--pool-max",
                "5",
            ],
        ):
            res = _invoke_with_transport(runner, subcmd_args, handler)
            assert res.exit_code != 0
            assert not called


class TestPoolCreateUpdateDelete:
    def test_create_with_flags_builds_exact_create_pool_request(
        self, runner: CliRunner
    ) -> None:
        sent_body: dict[str, Any] = {}

        def handler(request: httpx.Request) -> httpx.Response:
            nonlocal sent_body
            assert request.method == "POST"
            assert str(request.url) == "https://api.sandbox.local:8443/v1/pools"
            sent_body = json.loads(request.content.decode("utf-8"))
            return httpx.Response(201, json=_sample_pool(sent_body["name"]))

        res = _invoke_with_transport(
            runner,
            [
                "pool",
                "create",
                "--name",
                "py-pool",
                "--image",
                "python:3.12",
                "--container-name",
                "worker",
                "--execd-image",
                "registry.local/opensandbox/execd:v1.3.0",
                "--task-executor-image",
                "registry.local/opensandbox/task-executor:v1.3.0",
                "--env",
                "ENV=prod",
                "--resource",
                "cpu=1",
                "--resource",
                "memory=2Gi",
                "--buffer-min",
                "1",
                "--buffer-max",
                "3",
                "--pool-min",
                "0",
                "--pool-max",
                "10",
                "-o",
                "json",
            ],
            handler,
        )
        assert res.exit_code == 0, res.output
        assert sent_body == {
            "name": "py-pool",
            "template": {
                "spec": {
                    "volumes": [
                        {"name": "sandbox-storage", "emptyDir": {}},
                        {"name": "opensandbox-bin", "emptyDir": {}},
                        {"name": "sandbox-logs", "emptyDir": {}},
                    ],
                    "initContainers": [
                        {
                            "name": "task-executor-installer",
                            "image": "registry.local/opensandbox/task-executor:v1.3.0",
                            "command": ["/bin/sh", "-c"],
                            "args": [
                                "cp /workspace/server /opt/opensandbox/task-executor && "
                                "chmod +x /opt/opensandbox/task-executor"
                            ],
                            "volumeMounts": [
                                {"name": "opensandbox-bin", "mountPath": "/opt/opensandbox"}
                            ],
                        },
                        {
                            "name": "execd-installer",
                            "image": "registry.local/opensandbox/execd:v1.3.0",
                            "command": ["/bin/sh", "-c"],
                            "args": [
                                "cp ./execd /opt/opensandbox/execd && "
                                "cp ./bootstrap.sh /opt/opensandbox/bootstrap.sh && "
                                "chmod +x /opt/opensandbox/execd && "
                                "chmod +x /opt/opensandbox/bootstrap.sh"
                            ],
                            "volumeMounts": [
                                {"name": "opensandbox-bin", "mountPath": "/opt/opensandbox"}
                            ],
                        },
                    ],
                    "containers": [
                        {
                            "name": "worker",
                            "image": "python:3.12",
                            "command": [
                                "/bin/sh",
                                "-c",
                                "exec /opt/opensandbox/task-executor -listen-addr=0.0.0.0:5758 -log-dir=/tmp",
                            ],
                            "env": [
                                {"name": "SANDBOX_MAIN_CONTAINER", "value": "main"},
                                {"name": "EXECD_ENVS", "value": "/opt/opensandbox/.env"},
                                {"name": "EXECD", "value": "/opt/opensandbox/execd"},
                                {"name": "ENV", "value": "prod"},
                            ],
                            "volumeMounts": [
                                {"name": "sandbox-storage", "mountPath": "/var/lib/sandbox"},
                                {"name": "opensandbox-bin", "mountPath": "/opt/opensandbox"},
                                {"name": "sandbox-logs", "mountPath": "/workspace/logs"},
                            ],
                            "resources": {
                                "limits": {"cpu": "1", "memory": "2Gi"},
                                "requests": {"cpu": "1", "memory": "2Gi"},
                            },
                        }
                    ],
                }
            },
            "capacitySpec": {
                "bufferMax": 3,
                "bufferMin": 1,
                "poolMax": 10,
                "poolMin": 0,
            },
        }
        assert json.loads(res.stdout)["name"] == "py-pool"

    def test_create_with_yaml_file_and_stdin(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        spec = {
            "name": "yaml-pool",
            "template": {
                "spec": {"containers": [{"name": "sandbox", "image": "ubuntu:24.04"}]}
            },
            "capacitySpec": {
                "bufferMax": 4,
                "bufferMin": 2,
                "poolMax": 12,
                "poolMin": 2,
            },
        }
        spec_path = tmp_path / "pool.yaml"
        spec_path.write_text(yaml.safe_dump(spec), encoding="utf-8")

        bodies: list[dict[str, Any]] = []

        def handler(request: httpx.Request) -> httpx.Response:
            payload = json.loads(request.content.decode("utf-8"))
            bodies.append(payload)
            return httpx.Response(201, json=_sample_pool(payload["name"]))

        res_file = _invoke_with_transport(
            runner, ["pool", "create", "-f", str(spec_path), "-o", "table"], handler
        )
        assert res_file.exit_code == 0, res_file.output
        assert "Pool Created" in res_file.stdout

        res_stdin = _invoke_with_transport(
            runner,
            ["pool", "create", "-f", "-", "-o", "json"],
            handler,
            input_text=json.dumps(spec),
        )
        assert res_stdin.exit_code == 0, res_stdin.output
        assert bodies == [spec, spec]

    def test_create_validation_errors(self, runner: CliRunner, tmp_path: Path) -> None:
        def handler(_request: httpx.Request) -> httpx.Response:
            raise AssertionError("HTTP should not be called on validation failure")

        # bufferMin > bufferMax
        bad_bounds = _invoke_with_transport(
            runner,
            [
                "pool",
                "create",
                "--name",
                "py-pool",
                "--image",
                "python:3.12",
                "--buffer-min",
                "5",
                "--buffer-max",
                "2",
                "--pool-max",
                "10",
            ],
            handler,
        )
        assert bad_bounds.exit_code != 0
        assert "bufferMin must not exceed" in bad_bounds.output

        # Invalid K8s pool name
        bad_name = _invoke_with_transport(
            runner,
            [
                "pool",
                "create",
                "--name",
                "Invalid_Name",
                "--image",
                "python:3.12",
                "--buffer-max",
                "2",
                "--pool-max",
                "10",
            ],
            handler,
        )
        assert bad_name.exit_code != 0

        # Bool instead of int in YAML file must be rejected
        bad_yaml = tmp_path / "bad.yaml"
        bad_yaml.write_text(
            yaml.safe_dump(
                {
                    "name": "ok-name",
                    "template": {"spec": {}},
                    "capacitySpec": {
                        "bufferMax": True,
                        "bufferMin": 0,
                        "poolMax": 5,
                        "poolMin": 0,
                    },
                }
            ),
            encoding="utf-8",
        )
        bad_type = _invoke_with_transport(
            runner, ["pool", "create", "-f", str(bad_yaml)], handler
        )
        assert bad_type.exit_code != 0

    def test_update_flags_and_file(self, runner: CliRunner, tmp_path: Path) -> None:
        sent: list[tuple[str, dict[str, Any]]] = []

        def handler(request: httpx.Request) -> httpx.Response:
            assert request.method == "PUT"
            sent.append(
                (
                    request.url.raw_path.decode("ascii"),
                    json.loads(request.content.decode("utf-8")),
                )
            )
            return httpx.Response(
                200, json=_sample_pool("my-pool", buffer_min=2, buffer_max=6, pool_max=25)
            )

        res_flags = _invoke_with_transport(
            runner,
            [
                "pool",
                "update",
                "my-pool",
                "--buffer-min",
                "2",
                "--buffer-max",
                "6",
                "--pool-min",
                "1",
                "--pool-max",
                "25",
                "-o",
                "json",
            ],
            handler,
        )
        assert res_flags.exit_code == 0, res_flags.output
        assert sent[0] == (
            "/v1/pools/my-pool",
            {
                "capacitySpec": {
                    "bufferMax": 6,
                    "bufferMin": 2,
                    "poolMax": 25,
                    "poolMin": 1,
                }
            },
        )

        upd_file = tmp_path / "update.json"
        upd_file.write_text(
            json.dumps(
                {
                    "capacitySpec": {
                        "bufferMax": 8,
                        "bufferMin": 2,
                        "poolMax": 30,
                        "poolMin": 0,
                    }
                }
            ),
            encoding="utf-8",
        )
        res_file = _invoke_with_transport(
            runner, ["pool", "update", "my-pool", "-f", str(upd_file)], handler
        )
        assert res_file.exit_code == 0, res_file.output
        assert sent[1][1]["capacitySpec"]["bufferMax"] == 8

    def test_delete_pool(self, runner: CliRunner) -> None:
        def handler(request: httpx.Request) -> httpx.Response:
            assert request.method == "DELETE"
            assert request.url.raw_path == b"/v1/pools/my-pool"
            return httpx.Response(204)

        res = _invoke_with_transport(
            runner, ["pool", "delete", "my-pool", "-o", "json"], handler
        )
        assert res.exit_code == 0, res.output
        assert json.loads(res.stdout) == {
            "status": "ok",
            "message": "Pool deleted: my-pool",
        }


class TestPoolErrorHandling:
    @pytest.mark.parametrize(
        ("status_code", "code", "message"),
        [
            (400, "SANDBOX::INVALID_PARAMETER", "Invalid capacitySpec."),
            (401, "UNAUTHORIZED", "Missing or invalid API key."),
            (404, "KUBERNETES::POOL_NOT_FOUND", "Pool 'ghost' not found."),
            (409, "KUBERNETES::POOL_ALREADY_EXISTS", "Pool 'dup' already exists."),
            (
                501,
                "KUBERNETES::POOL_NOT_SUPPORTED",
                "Pool management is only available when runtime.type is 'kubernetes'.",
            ),
        ],
    )
    def test_maps_server_http_errors_through_handle_errors(
        self,
        runner: CliRunner,
        status_code: int,
        code: str,
        message: str,
    ) -> None:
        def handler(_request: httpx.Request) -> httpx.Response:
            return httpx.Response(
                status_code,
                json={"code": code, "message": message},
                headers={"X-Request-ID": "req-pool-err"},
            )

        res = _invoke_with_transport(runner, ["pool", "get", "ghost"], handler)
        assert res.exit_code == 1
        assert message in res.stderr
        assert "Sandbox Error" in res.stderr


class TestSandboxCreateWithPoolRef:
    def test_sandbox_create_accepts_pool_ref_without_image(
        self, runner: CliRunner
    ) -> None:
        from unittest.mock import MagicMock

        mock_sb = MagicMock()
        mock_sb.id = "sb-pooled-1"

        def _fail_http(_req: httpx.Request) -> httpx.Response:
            raise AssertionError("SandboxSync.create is mocked")

        with patch(
            "opensandbox.sync.sandbox.SandboxSync.create",
            return_value=mock_sb,
        ) as mock_create:
            res = _invoke_with_transport(
                runner,
                [
                    "sandbox",
                    "create",
                    "--extension",
                    "poolRef=py-pool",
                    "--timeout",
                    "30m",
                    "-o",
                    "json",
                ],
                _fail_http,
            )

        assert res.exit_code == 0, res.output
        mock_create.assert_called_once()
        args, kwargs = mock_create.call_args
        assert args[0] is None
        assert kwargs["extensions"] == {"poolRef": "py-pool"}
        payload = json.loads(res.stdout)
        assert payload["id"] == "sb-pooled-1"
        assert payload["pool_ref"] == "py-pool"
        assert "image" not in payload

    def test_sandbox_create_pool_ref_does_not_inject_default_image(
        self, runner: CliRunner
    ) -> None:
        from unittest.mock import MagicMock

        mock_sb = MagicMock()
        mock_sb.id = "sb-pooled-2"

        resolved = {
            "api_key": "secret-api-key",
            "domain": "api.sandbox.local:8443",
            "protocol": "https",
            "request_timeout": 30,
            "use_server_proxy": False,
            "color": False,
            "default_image": "python:3.11-default",
            "default_timeout": None,
        }
        ctx = ClientContext(
            resolved_config=resolved,
            config_path=Path("/tmp/mock-config.toml"),
            cli_overrides={},
        )

        with patch("opensandbox_cli.main.resolve_config", return_value=resolved), patch(
            "opensandbox_cli.main.ClientContext", return_value=ctx
        ), patch(
            "opensandbox.sync.sandbox.SandboxSync.create",
            return_value=mock_sb,
        ) as mock_create:
            res = runner.invoke(
                cli,
                ["sandbox", "create", "--extension", "poolRef=py-pool", "-o", "json"],
            )

        assert res.exit_code == 0, res.output
        args, kwargs = mock_create.call_args
        assert args[0] is None
        assert kwargs["extensions"] == {"poolRef": "py-pool"}

    def test_sandbox_create_rejects_blank_pool_ref_and_snapshot_conflict(
        self, runner: CliRunner
    ) -> None:
        def _fail_http(_req: httpx.Request) -> httpx.Response:
            raise AssertionError("HTTP should not be called")

        blank_res = _invoke_with_transport(
            runner,
            ["sandbox", "create", "--extension", "poolRef=   "],
            _fail_http,
        )
        assert blank_res.exit_code != 0
        assert "Sandbox image is required" in blank_res.output

        snap_conflict = _invoke_with_transport(
            runner,
            [
                "sandbox",
                "create",
                "--snapshot-id",
                "snap-1",
                "--extension",
                "poolRef=py-pool",
            ],
            _fail_http,
        )
        assert snap_conflict.exit_code != 0
        assert "cannot be combined" in snap_conflict.output

    def test_sandbox_create_request_file_accepts_pool_ref_startup_source(
        self, runner: CliRunner, tmp_path: Path
    ) -> None:
        from unittest.mock import MagicMock

        req_file = tmp_path / "pooled-sandbox.json"
        req_file.write_text(
            json.dumps(
                {
                    "extensions": {"poolRef": "py-pool"},
                    "timeout": 600,
                }
            ),
            encoding="utf-8",
        )
        mock_sb = MagicMock()
        mock_sb.id = "sb-pooled-file"

        def _fail_http(_req: httpx.Request) -> httpx.Response:
            raise AssertionError("SandboxSync.create is mocked")

        with patch(
            "opensandbox.sync.sandbox.SandboxSync.create",
            return_value=mock_sb,
        ) as mock_create:
            res = _invoke_with_transport(
                runner,
                ["sandbox", "create", "-f", str(req_file), "-o", "json"],
                _fail_http,
            )

        assert res.exit_code == 0, res.output
        args, kwargs = mock_create.call_args
        assert args[0] is None
        assert kwargs["extensions"] == {"poolRef": "py-pool"}
        assert json.loads(res.stdout)["pool_ref"] == "py-pool"
