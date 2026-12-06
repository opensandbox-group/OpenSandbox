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
from pathlib import Path
from typing import Any

import click
import yaml
from opensandbox.models.pools import (
    CreatePoolRequest,
    PoolCapacitySpec,
    PoolInfo,
    UpdatePoolRequest,
)
from pydantic import BaseModel, ValidationError

from opensandbox_cli.client import ClientContext
from opensandbox_cli.utils import (
    KEY_VALUE,
    handle_errors,
    output_option,
    prepare_output,
    validation_message,
)


def _validate_pool_name(pool_name: str) -> str:
    """Validate ``pool_name`` as a non-empty single path segment."""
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
    return pool_name


def _known_fields(model_cls: type[BaseModel]) -> set[str]:
    return set(model_cls.model_fields) | {
        field.alias
        for field in model_cls.model_fields.values()
        if field.alias
    }


def _reject_unknown_pool_request_fields(
    data: dict[str, Any],
    model_cls: type[BaseModel],
    spec_file: str,
) -> None:
    unknown = sorted(set(data) - _known_fields(model_cls))
    if unknown:
        raise click.ClickException(
            f"Request file '{spec_file}' has unsupported fields: {', '.join(unknown)}."
        )
    cap_raw = data.get("capacitySpec", data.get("capacity_spec"))
    if isinstance(cap_raw, dict):
        unknown_cap = sorted(set(cap_raw) - _known_fields(PoolCapacitySpec))
        if unknown_cap:
            raise click.ClickException(
                f"Request file '{spec_file}' has unsupported capacitySpec fields: "
                f"{', '.join(unknown_cap)}."
            )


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


def _pool_wire_dict(pool: PoolInfo) -> dict[str, Any]:
    return pool.model_dump(mode="json", by_alias=True, exclude_none=True)


def _pool_flat_dict(pool: PoolInfo) -> dict[str, Any]:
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
    mgr = obj.get_manager()
    with obj.output.spinner("Fetching pools..."):
        result = mgr.list_pools()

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
    _validate_pool_name(pool_name)
    mgr = obj.get_manager()
    with obj.output.spinner(f"Fetching pool {pool_name}..."):
        pool = mgr.get_pool(pool_name)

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
        _reject_unknown_pool_request_fields(data, CreatePoolRequest, spec_file)
        try:
            request = CreatePoolRequest.model_validate(data)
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
            request = CreatePoolRequest(
                name=name,
                template=pod_template,
                capacitySpec=PoolCapacitySpec(
                    bufferMax=buffer_max,
                    bufferMin=buffer_min if buffer_min is not None else 0,
                    poolMax=pool_max,
                    poolMin=pool_min if pool_min is not None else 0,
                ),
            )
        except ValidationError as exc:
            raise click.ClickException(
                f"Invalid pool configuration: {validation_message(exc)}"
            ) from exc

    mgr = obj.get_manager()
    with obj.output.spinner(f"Creating pool {request.name}..."):
        pool = mgr.create_pool(request)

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
    _validate_pool_name(pool_name)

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
        _reject_unknown_pool_request_fields(data, UpdatePoolRequest, spec_file)
        try:
            request = UpdatePoolRequest.model_validate(data)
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
            request = UpdatePoolRequest(
                capacitySpec=PoolCapacitySpec(
                    bufferMax=buffer_max,
                    bufferMin=buffer_min,
                    poolMax=pool_max,
                    poolMin=pool_min,
                )
            )
        except ValidationError as exc:
            raise click.ClickException(
                f"Invalid pool capacity configuration: {validation_message(exc)}"
            ) from exc

    mgr = obj.get_manager()
    with obj.output.spinner(f"Updating pool {pool_name}..."):
        pool = mgr.update_pool(pool_name, request)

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
    _validate_pool_name(pool_name)
    mgr = obj.get_manager()
    with obj.output.spinner(f"Deleting pool {pool_name}..."):
        mgr.delete_pool(pool_name)
    obj.output.success(f"Pool deleted: {pool_name}")
