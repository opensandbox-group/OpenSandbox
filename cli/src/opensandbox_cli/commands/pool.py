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

"""Resource pool management commands: list, get, create, update, delete."""

from __future__ import annotations

import json
import urllib.parse
from datetime import datetime, timedelta
from pathlib import Path
from typing import Annotated, Any

import click
import httpx
import yaml
from opensandbox._httpx import build_redirect_client_options
from opensandbox.adapters.converter.exception_converter import ExceptionConverter
from opensandbox.adapters.converter.response_handler import (
    build_api_exception_from_httpx,
    extract_request_id,
)
from opensandbox.config.connection_sync import ConnectionConfigSync
from opensandbox.exceptions import SandboxApiException
from pydantic import (
    BaseModel,
    ConfigDict,
    Field,
    ValidationError,
    field_validator,
    model_validator,
)

from opensandbox_cli.client import ClientContext
from opensandbox_cli.utils import (
    KEY_VALUE,
    handle_errors,
    output_option,
    prepare_output,
    validation_message,
)


def _to_camel(value: str) -> str:
    parts = value.split("_")
    return parts[0] + "".join(word.capitalize() for word in parts[1:])


NonNegativeStrictInt = Annotated[int, Field(strict=True, ge=0)]


class PoolCapacitySpecRequest(BaseModel):
    """Client-side mirror of ``opensandbox_server.api.schema.PoolCapacitySpec``."""

    buffer_max: NonNegativeStrictInt
    buffer_min: NonNegativeStrictInt
    pool_max: NonNegativeStrictInt
    pool_min: NonNegativeStrictInt

    model_config = ConfigDict(
        alias_generator=_to_camel,
        populate_by_name=True,
        extra="forbid",
    )

    @model_validator(mode="after")
    def _validate_bounds(self) -> PoolCapacitySpecRequest:
        if self.buffer_min > self.buffer_max:
            raise ValueError(
                "capacitySpec.bufferMin must not exceed capacitySpec.bufferMax."
            )
        return self


class CreatePoolRequestModel(BaseModel):
    """Client-side mirror of ``opensandbox_server.api.schema.CreatePoolRequest``."""

    name: Annotated[
        str,
        Field(
            strict=True,
            pattern=r"^[a-z0-9]([-a-z0-9]*[a-z0-9])?$",
            max_length=253,
        ),
    ]
    template: dict[str, Any]
    capacity_spec: PoolCapacitySpecRequest

    model_config = ConfigDict(
        alias_generator=_to_camel,
        populate_by_name=True,
        extra="forbid",
    )

    @field_validator("template", mode="before")
    @classmethod
    def _validate_template_dict(cls, value: Any) -> dict[str, Any]:
        if type(value) is not dict:
            raise ValueError("template must be a JSON/YAML object.")
        return value


class UpdatePoolRequestModel(BaseModel):
    """Client-side mirror of ``opensandbox_server.api.schema.UpdatePoolRequest``."""

    capacity_spec: PoolCapacitySpecRequest

    model_config = ConfigDict(
        alias_generator=_to_camel,
        populate_by_name=True,
        extra="forbid",
    )


class PoolCapacitySpecResponse(BaseModel):
    buffer_max: int
    buffer_min: int
    pool_max: int
    pool_min: int

    model_config = ConfigDict(
        alias_generator=_to_camel,
        populate_by_name=True,
        extra="allow",
    )


class PoolStatusResponse(BaseModel):
    total: int
    allocated: int
    available: int
    revision: str

    model_config = ConfigDict(
        alias_generator=_to_camel,
        populate_by_name=True,
        extra="allow",
    )


class PoolResponseModel(BaseModel):
    name: str
    capacity_spec: PoolCapacitySpecResponse
    status: PoolStatusResponse | None = None
    created_at: datetime | None = None

    model_config = ConfigDict(
        alias_generator=_to_camel,
        populate_by_name=True,
        extra="allow",
    )


class ListPoolsResponseModel(BaseModel):
    items: list[PoolResponseModel]

    model_config = ConfigDict(extra="allow")


def _encode_pool_name(pool_name: str) -> str:
    """Validate and URL-encode ``pool_name`` as a single safe path segment."""
    if not pool_name or not pool_name.strip():
        raise click.ClickException("Pool name cannot be empty.")
    if (
        pool_name in (".", "..")
        or "/" in pool_name
        or "\\" in pool_name
        or "\x00" in pool_name
        or any(ch.isspace() or ord(ch) < 32 or ord(ch) == 127 for ch in pool_name)
    ):
        raise click.ClickException(
            f"Invalid pool name '{pool_name}': pool name must be a single path segment without slashes or whitespace."
        )
    return urllib.parse.quote(pool_name, safe="")


def _load_spec_object(spec_file: str, *, label: str = "request") -> dict[str, Any]:
    """Load a JSON or YAML object from a file path or '-' (stdin)."""
    try:
        if spec_file == "-":
            raw = click.get_text_stream("stdin").read()
        else:
            path = Path(spec_file)
            if not path.is_file():
                raise click.ClickException(f"File not found: {spec_file}")
            raw = path.read_text(encoding="utf-8")
        data = yaml.safe_load(raw)
    except click.ClickException:
        raise
    except (OSError, UnicodeError, yaml.YAMLError) as exc:
        raise click.ClickException(
            f"Cannot read {label} file '{spec_file}': {exc}"
        ) from exc

    if type(data) is not dict:
        raise click.ClickException(
            f"{label.capitalize()} file '{spec_file}' must contain a JSON/YAML object."
        )

    try:
        normalized = json.loads(json.dumps(data, allow_nan=False))
    except (TypeError, ValueError) as exc:
        raise click.ClickException(
            f"{label.capitalize()} file '{spec_file}' contains non-JSON-compatible values: {exc}"
        ) from exc

    return normalized


def _resolve_connection_config(obj: ClientContext) -> ConnectionConfigSync:
    conn = getattr(obj, "connection_config", None)
    if isinstance(conn, ConnectionConfigSync):
        return conn
    cfg = obj.resolved_config
    return ConnectionConfigSync(
        api_key=cfg.get("api_key"),
        domain=cfg.get("domain"),
        protocol=cfg.get("protocol", "http"),
        request_timeout=timedelta(seconds=cfg.get("request_timeout", 30)),
        use_server_proxy=cfg.get("use_server_proxy", False),
    )


class PoolClient:
    """Synchronous HTTP client for Lifecycle Server ``/v1/pools`` endpoints."""

    def __init__(self, connection_config: ConnectionConfigSync) -> None:
        self.connection_config = connection_config
        base_url = connection_config.get_base_url()
        api_key = connection_config.get_api_key()
        timeout = httpx.Timeout(connection_config.request_timeout.total_seconds())

        headers = {
            "Accept": "application/json",
            "User-Agent": connection_config.user_agent,
            **connection_config.headers,
        }
        if api_key:
            headers["OPEN-SANDBOX-API-KEY"] = api_key

        self._owns_client = connection_config.transport is None
        transport = (
            connection_config.transport
            if connection_config.transport is not None
            else connection_config.new_owned_transport()
        )
        self._httpx_client = httpx.Client(
            base_url=base_url,
            headers=headers,
            timeout=timeout,
            transport=transport,
            **build_redirect_client_options(connection_config, base_url),
        )

    @classmethod
    def from_context(cls, obj: ClientContext) -> PoolClient:
        return cls(_resolve_connection_config(obj))

    def close(self) -> None:
        if self._owns_client:
            self._httpx_client.close()

    def __enter__(self) -> PoolClient:
        return self

    def __exit__(self, exc_type: Any, exc_val: Any, exc_tb: Any) -> None:
        self.close()

    def _request(
        self,
        method: str,
        path: str,
        *,
        operation: str,
        json_body: dict[str, Any] | None = None,
    ) -> httpx.Response:
        try:
            response = self._httpx_client.request(method, path, json=json_body)
            if response.status_code >= 300:
                raise build_api_exception_from_httpx(response, operation)
            return response
        except Exception as exc:
            raise ExceptionConverter.to_sandbox_exception(exc) from exc

    def _parse_model(
        self,
        response: httpx.Response,
        model_cls: type[BaseModel],
        operation: str,
    ) -> Any:
        try:
            payload = response.json()
            return model_cls.model_validate(payload)
        except (ValueError, ValidationError) as exc:
            raise SandboxApiException(
                message=f"{operation} failed: unexpected response payload",
                status_code=response.status_code,
                request_id=extract_request_id(response.headers),
                response_body=response.content,
                cause=exc,
            ) from exc

    def list_pools(self) -> ListPoolsResponseModel:
        resp = self._request("GET", "/pools", operation="List pools")
        return self._parse_model(resp, ListPoolsResponseModel, "List pools")

    def get_pool(self, pool_name: str) -> PoolResponseModel:
        encoded = _encode_pool_name(pool_name)
        resp = self._request(
            "GET", f"/pools/{encoded}", operation=f"Get pool '{pool_name}'"
        )
        return self._parse_model(resp, PoolResponseModel, f"Get pool '{pool_name}'")

    def create_pool(self, request: CreatePoolRequestModel) -> PoolResponseModel:
        payload = request.model_dump(mode="json", by_alias=True)
        resp = self._request(
            "POST",
            "/pools",
            operation=f"Create pool '{request.name}'",
            json_body=payload,
        )
        return self._parse_model(
            resp, PoolResponseModel, f"Create pool '{request.name}'"
        )

    def update_pool(
        self, pool_name: str, request: UpdatePoolRequestModel
    ) -> PoolResponseModel:
        encoded = _encode_pool_name(pool_name)
        payload = request.model_dump(mode="json", by_alias=True)
        resp = self._request(
            "PUT",
            f"/pools/{encoded}",
            operation=f"Update pool '{pool_name}'",
            json_body=payload,
        )
        return self._parse_model(
            resp, PoolResponseModel, f"Update pool '{pool_name}'"
        )

    def delete_pool(self, pool_name: str) -> None:
        encoded = _encode_pool_name(pool_name)
        self._request(
            "DELETE", f"/pools/{encoded}", operation=f"Delete pool '{pool_name}'"
        )


def _pool_wire_dict(pool: PoolResponseModel) -> dict[str, Any]:
    return pool.model_dump(mode="json", by_alias=True, exclude_none=True)


def _pool_flat_dict(pool: PoolResponseModel) -> dict[str, Any]:
    raw = pool.model_dump(mode="json")
    return {
        "name": pool.name,
        "available": pool.status.available if pool.status is not None else None,
        "allocated": pool.status.allocated if pool.status is not None else None,
        "total": pool.status.total if pool.status is not None else None,
        "buffer_min": pool.capacity_spec.buffer_min,
        "buffer_max": pool.capacity_spec.buffer_max,
        "pool_min": pool.capacity_spec.pool_min,
        "pool_max": pool.capacity_spec.pool_max,
        "revision": pool.status.revision if pool.status is not None else None,
        "created_at": raw.get("created_at"),
    }


DEFAULT_EXECD_IMAGE = "opensandbox/execd:latest"
DEFAULT_TASK_EXECUTOR_IMAGE = "opensandbox/task-executor:latest"


def _build_pod_template(
    *,
    image: str,
    container_name: str | None,
    execd_image: str | None,
    task_executor_image: str | None,
    envs: tuple[tuple[str, str], ...],
    resources_kv: tuple[tuple[str, str], ...],
) -> dict[str, Any]:
    """Build a pool PodTemplateSpec with OpenSandbox task-executor and execd staged."""
    if not image.strip():
        raise click.ClickException("Container image cannot be empty.")
    resolved_container_name = (container_name or "sandbox").strip()
    if not resolved_container_name:
        raise click.ClickException("Container name cannot be empty.")
    resolved_execd_image = (execd_image or DEFAULT_EXECD_IMAGE).strip()
    if not resolved_execd_image:
        raise click.ClickException("Execd image cannot be empty.")
    resolved_task_executor_image = (
        task_executor_image or DEFAULT_TASK_EXECUTOR_IMAGE
    ).strip()
    if not resolved_task_executor_image:
        raise click.ClickException("Task-executor image cannot be empty.")

    merged_env: dict[str, str] = {
        "SANDBOX_MAIN_CONTAINER": "main",
        "EXECD_ENVS": "/opt/opensandbox/.env",
        "EXECD": "/opt/opensandbox/execd",
    }
    merged_env.update(dict(envs))

    container: dict[str, Any] = {
        "name": resolved_container_name,
        "image": image,
        "command": [
            "/bin/sh",
            "-c",
            "exec /opt/opensandbox/task-executor -listen-addr=0.0.0.0:5758 -log-dir=/tmp",
        ],
        "env": [{"name": k, "value": v} for k, v in merged_env.items()],
        "volumeMounts": [
            {"name": "sandbox-storage", "mountPath": "/var/lib/sandbox"},
            {"name": "opensandbox-bin", "mountPath": "/opt/opensandbox"},
            {"name": "sandbox-logs", "mountPath": "/workspace/logs"},
        ],
    }
    if resources_kv:
        res_map = dict(resources_kv)
        container["resources"] = {"limits": res_map, "requests": dict(res_map)}

    return {
        "spec": {
            "volumes": [
                {"name": "sandbox-storage", "emptyDir": {}},
                {"name": "opensandbox-bin", "emptyDir": {}},
                {"name": "sandbox-logs", "emptyDir": {}},
            ],
            "initContainers": [
                {
                    "name": "task-executor-installer",
                    "image": resolved_task_executor_image,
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
                    "image": resolved_execd_image,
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
            "containers": [container],
        }
    }


@click.group("pool", invoke_without_command=True)
@click.pass_context
def pool_group(ctx: click.Context) -> None:
    """🏊 Manage pre-warmed sandbox resource pools."""
    if ctx.invoked_subcommand is None:
        click.echo(ctx.get_help())


@pool_group.command("list")
@output_option("table", "json", "yaml")
@click.pass_obj
@handle_errors
def pool_list(obj: ClientContext, output_format: str | None) -> None:
    """List pre-warmed resource pools."""
    prepare_output(obj, output_format, allowed=("table", "json", "yaml"), fallback="table")
    with obj.output.spinner("Fetching pools..."), PoolClient.from_context(obj) as client:
        result = client.list_pools()

    if not result.items:
        if obj.output.fmt in ("json", "yaml"):
            obj.output.print_dict({"items": []}, title="Pools")
        else:
            obj.output.info("No pools found.")
        return

    if obj.output.fmt in ("json", "yaml"):
        obj.output.print_dict(
            {"items": [_pool_wire_dict(item) for item in result.items]},
            title="Pools",
        )
        return

    rows = [
        {
            "name": item.name,
            "available": item.status.available if item.status is not None else None,
            "allocated": item.status.allocated if item.status is not None else None,
            "total": item.status.total if item.status is not None else None,
            "buffer": f"{item.capacity_spec.buffer_min}/{item.capacity_spec.buffer_max}",
            "pool": f"{item.capacity_spec.pool_min}/{item.capacity_spec.pool_max}",
        }
        for item in result.items
    ]
    obj.output.print_rows(
        rows,
        columns=["name", "available", "allocated", "total", "buffer", "pool"],
        title="Pools",
    )


@pool_group.command("get")
@click.argument("pool_name")
@output_option("table", "json", "yaml")
@click.pass_obj
@handle_errors
def pool_get(obj: ClientContext, pool_name: str, output_format: str | None) -> None:
    """Get details for a resource pool by name."""
    prepare_output(obj, output_format, allowed=("table", "json", "yaml"), fallback="table")
    with obj.output.spinner(f"Fetching pool {pool_name}..."), PoolClient.from_context(
        obj
    ) as client:
        pool = client.get_pool(pool_name)

    if obj.output.fmt in ("json", "yaml"):
        obj.output.print_dict(_pool_wire_dict(pool), title="Pool Info")
        return

    obj.output.print_dict(_pool_flat_dict(pool), title="Pool Info")


@pool_group.command("create")
@click.option(
    "--file",
    "-f",
    "spec_file",
    default=None,
    help=(
        "JSON/YAML CreatePoolRequest file (or '-' for stdin) with keys: "
        "name, template, capacitySpec. Mutually exclusive with request-building flags."
    ),
)
@click.option("--name", "-n", default=None, help="Unique Kubernetes-compatible pool name.")
@click.option(
    "--image",
    "-i",
    default=None,
    help="Container image for a single-container PodTemplateSpec (or use --template-file).",
)
@click.option(
    "--template-file",
    default=None,
    help="JSON/YAML Kubernetes PodTemplateSpec file (mutually exclusive with --image).",
)
@click.option(
    "--container-name",
    default=None,
    help="Container name when using --image (defaults to 'sandbox').",
)
@click.option(
    "--execd-image",
    default=None,
    help=(
        f"Init-container image supplying execd and bootstrap.sh when using --image "
        f"(defaults to '{DEFAULT_EXECD_IMAGE}')."
    ),
)
@click.option(
    "--task-executor-image",
    default=None,
    help=(
        f"Init-container image supplying task-executor when using --image "
        f"(defaults to '{DEFAULT_TASK_EXECUTOR_IMAGE}')."
    ),
)
@click.option(
    "--env",
    "-e",
    "envs",
    multiple=True,
    type=KEY_VALUE,
    help="Container environment variable (KEY=VALUE) when using --image. Repeatable.",
)
@click.option(
    "--resource",
    "resources_kv",
    multiple=True,
    type=KEY_VALUE,
    help="Container resource request/limit (e.g. cpu=1 memory=2Gi) when using --image. Repeatable.",
)
@click.option(
    "--buffer-max",
    type=click.IntRange(min=0),
    default=None,
    help="Maximum number of nodes kept in the warm buffer.",
)
@click.option(
    "--buffer-min",
    type=click.IntRange(min=0),
    default=None,
    help="Minimum number of nodes kept in the warm buffer (defaults to 0).",
)
@click.option(
    "--pool-max",
    type=click.IntRange(min=0),
    default=None,
    help="Maximum total number of nodes allowed in the pool.",
)
@click.option(
    "--pool-min",
    type=click.IntRange(min=0),
    default=None,
    help="Minimum total number of nodes in the pool (defaults to 0).",
)
@output_option("table", "json", "yaml")
@click.pass_obj
@handle_errors
def pool_create(
    obj: ClientContext,
    spec_file: str | None,
    name: str | None,
    image: str | None,
    template_file: str | None,
    container_name: str | None,
    execd_image: str | None,
    task_executor_image: str | None,
    envs: tuple[tuple[str, str], ...],
    resources_kv: tuple[tuple[str, str], ...],
    buffer_max: int | None,
    buffer_min: int | None,
    pool_max: int | None,
    pool_min: int | None,
    output_format: str | None,
) -> None:
    """Create a pre-warmed resource pool."""
    prepare_output(obj, output_format, allowed=("table", "json", "yaml"), fallback="table")

    if spec_file is not None:
        conflicts: list[str] = []
        if name is not None:
            conflicts.append("--name")
        if image is not None:
            conflicts.append("--image")
        if template_file is not None:
            conflicts.append("--template-file")
        if container_name is not None:
            conflicts.append("--container-name")
        if execd_image is not None:
            conflicts.append("--execd-image")
        if task_executor_image is not None:
            conflicts.append("--task-executor-image")
        if envs:
            conflicts.append("--env")
        if resources_kv:
            conflicts.append("--resource")
        if buffer_max is not None:
            conflicts.append("--buffer-max")
        if buffer_min is not None:
            conflicts.append("--buffer-min")
        if pool_max is not None:
            conflicts.append("--pool-max")
        if pool_min is not None:
            conflicts.append("--pool-min")
        if conflicts:
            raise click.ClickException(
                f"--file cannot be combined with: {', '.join(conflicts)}."
            )
        data = _load_spec_object(spec_file, label="request")
        try:
            request = CreatePoolRequestModel.model_validate(data)
        except ValidationError as exc:
            raise click.ClickException(
                f"Invalid request file '{spec_file}': {validation_message(exc)}"
            ) from exc
    else:
        if image is not None and template_file is not None:
            raise click.ClickException(
                "--image and --template-file are mutually exclusive."
            )
        if template_file is not None:
            image_only_conflicts: list[str] = []
            if container_name is not None:
                image_only_conflicts.append("--container-name")
            if execd_image is not None:
                image_only_conflicts.append("--execd-image")
            if task_executor_image is not None:
                image_only_conflicts.append("--task-executor-image")
            if envs:
                image_only_conflicts.append("--env")
            if resources_kv:
                image_only_conflicts.append("--resource")
            if image_only_conflicts:
                raise click.ClickException(
                    f"--template-file cannot be combined with: {', '.join(image_only_conflicts)}."
                )

        missing: list[str] = []
        if not name:
            missing.append("--name")
        if image is None and template_file is None:
            missing.append("--image (or --template-file)")
        if buffer_max is None:
            missing.append("--buffer-max")
        if pool_max is None:
            missing.append("--pool-max")
        if missing:
            raise click.ClickException(
                f"Missing required options: {', '.join(missing)} (or pass --file)."
            )

        assert name is not None
        assert buffer_max is not None
        assert pool_max is not None

        if template_file is not None:
            pod_template = _load_spec_object(template_file, label="template")
        else:
            assert image is not None
            pod_template = _build_pod_template(
                image=image,
                container_name=container_name,
                execd_image=execd_image,
                task_executor_image=task_executor_image,
                envs=envs,
                resources_kv=resources_kv,
            )

        try:
            request = CreatePoolRequestModel(
                name=name,
                template=pod_template,
                capacity_spec=PoolCapacitySpecRequest(
                    buffer_max=buffer_max,
                    buffer_min=buffer_min if buffer_min is not None else 0,
                    pool_max=pool_max,
                    pool_min=pool_min if pool_min is not None else 0,
                ),
            )
        except ValidationError as exc:
            raise click.ClickException(
                f"Invalid pool configuration: {validation_message(exc)}"
            ) from exc

    with obj.output.spinner(f"Creating pool {request.name}..."), PoolClient.from_context(
        obj
    ) as client:
        pool = client.create_pool(request)

    if obj.output.fmt in ("json", "yaml"):
        obj.output.print_dict(_pool_wire_dict(pool), title="Pool Created")
        return

    details: dict[str, Any] = {
        "name": pool.name,
        "buffer_min": pool.capacity_spec.buffer_min,
        "buffer_max": pool.capacity_spec.buffer_max,
        "pool_min": pool.capacity_spec.pool_min,
        "pool_max": pool.capacity_spec.pool_max,
    }
    if pool.status is not None:
        details["available"] = pool.status.available
        details["allocated"] = pool.status.allocated
        details["total"] = pool.status.total
    obj.output.success_panel(details, title="Pool Created")


@pool_group.command("update")
@click.argument("pool_name")
@click.option(
    "--file",
    "-f",
    "spec_file",
    default=None,
    help=(
        "JSON/YAML UpdatePoolRequest file (or '-' for stdin) containing capacitySpec. "
        "Mutually exclusive with capacity flags."
    ),
)
@click.option(
    "--buffer-max",
    type=click.IntRange(min=0),
    default=None,
    help="Maximum number of nodes kept in the warm buffer.",
)
@click.option(
    "--buffer-min",
    type=click.IntRange(min=0),
    default=None,
    help="Minimum number of nodes kept in the warm buffer.",
)
@click.option(
    "--pool-max",
    type=click.IntRange(min=0),
    default=None,
    help="Maximum total number of nodes allowed in the pool.",
)
@click.option(
    "--pool-min",
    type=click.IntRange(min=0),
    default=None,
    help="Minimum total number of nodes in the pool.",
)
@output_option("table", "json", "yaml")
@click.pass_obj
@handle_errors
def pool_update(
    obj: ClientContext,
    pool_name: str,
    spec_file: str | None,
    buffer_max: int | None,
    buffer_min: int | None,
    pool_max: int | None,
    pool_min: int | None,
    output_format: str | None,
) -> None:
    """Update capacity configuration for an existing resource pool."""
    prepare_output(obj, output_format, allowed=("table", "json", "yaml"), fallback="table")
    # Validate pool_name before doing any file or request validation.
    _encode_pool_name(pool_name)

    if spec_file is not None:
        conflicts: list[str] = []
        if buffer_max is not None:
            conflicts.append("--buffer-max")
        if buffer_min is not None:
            conflicts.append("--buffer-min")
        if pool_max is not None:
            conflicts.append("--pool-max")
        if pool_min is not None:
            conflicts.append("--pool-min")
        if conflicts:
            raise click.ClickException(
                f"--file cannot be combined with: {', '.join(conflicts)}."
            )
        data = _load_spec_object(spec_file, label="request")
        try:
            request = UpdatePoolRequestModel.model_validate(data)
        except ValidationError as exc:
            raise click.ClickException(
                f"Invalid request file '{spec_file}': {validation_message(exc)}"
            ) from exc
    else:
        missing = [
            flag
            for flag, val in (
                ("--buffer-max", buffer_max),
                ("--buffer-min", buffer_min),
                ("--pool-max", pool_max),
                ("--pool-min", pool_min),
            )
            if val is None
        ]
        if missing:
            raise click.ClickException(
                f"Missing required options: {', '.join(missing)} (or pass --file)."
            )
        assert buffer_max is not None
        assert buffer_min is not None
        assert pool_max is not None
        assert pool_min is not None

        try:
            request = UpdatePoolRequestModel(
                capacity_spec=PoolCapacitySpecRequest(
                    buffer_max=buffer_max,
                    buffer_min=buffer_min,
                    pool_max=pool_max,
                    pool_min=pool_min,
                )
            )
        except ValidationError as exc:
            raise click.ClickException(
                f"Invalid pool capacity configuration: {validation_message(exc)}"
            ) from exc

    with obj.output.spinner(f"Updating pool {pool_name}..."), PoolClient.from_context(
        obj
    ) as client:
        pool = client.update_pool(pool_name, request)

    if obj.output.fmt in ("json", "yaml"):
        obj.output.print_dict(_pool_wire_dict(pool), title="Pool Updated")
        return

    details: dict[str, Any] = {
        "name": pool.name,
        "buffer_min": pool.capacity_spec.buffer_min,
        "buffer_max": pool.capacity_spec.buffer_max,
        "pool_min": pool.capacity_spec.pool_min,
        "pool_max": pool.capacity_spec.pool_max,
    }
    if pool.status is not None:
        details["available"] = pool.status.available
        details["allocated"] = pool.status.allocated
        details["total"] = pool.status.total
    obj.output.success_panel(details, title="Pool Updated")


@pool_group.command("delete")
@click.argument("pool_name")
@output_option("table", "json", "yaml")
@click.pass_obj
@handle_errors
def pool_delete(
    obj: ClientContext, pool_name: str, output_format: str | None
) -> None:
    """Delete a resource pool by name."""
    prepare_output(obj, output_format, allowed=("table", "json", "yaml"), fallback="table")
    _encode_pool_name(pool_name)
    with obj.output.spinner(f"Deleting pool {pool_name}..."), PoolClient.from_context(
        obj
    ) as client:
        client.delete_pool(pool_name)
    obj.output.success(f"Pool deleted: {pool_name}")
