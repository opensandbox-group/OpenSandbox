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

"""Sandbox-local Credential Vault commands."""

from __future__ import annotations

from pathlib import Path
from typing import Any

import click
import yaml
from opensandbox.models.sandboxes import (
    Credential,
    CredentialBinding,
    CredentialBindingMutationSet,
    CredentialMutationSet,
)
from pydantic import BaseModel, ValidationError

from opensandbox_cli.client import ClientContext
from opensandbox_cli.utils import (
    handle_errors,
    output_option,
    prepare_output,
    validation_message,
)


def _read_payload(payload_file: str) -> dict[str, Any]:
    """Read a JSON/YAML object from a file path, FIFO, or stdin."""
    try:
        if payload_file == "-":
            # UTF-8 like the file branch; the text stream uses the ANSI code
            # page on Windows.
            raw = click.get_binary_stream("stdin").read().decode("utf-8")
        else:
            path = Path(payload_file)
            if path.is_dir():
                raise click.ClickException(
                    f"Payload path is a directory: {payload_file}"
                )
            try:
                raw = path.read_text(encoding="utf-8")
            except FileNotFoundError as exc:
                raise click.ClickException(
                    f"Payload file not found: {payload_file}"
                ) from exc
        payload = yaml.safe_load(raw)
    except click.ClickException:
        raise
    except Exception as exc:
        raise click.ClickException(
            f"Failed to read credential vault payload from {payload_file}: {exc}"
        ) from exc

    if not isinstance(payload, dict):
        raise click.ClickException("Credential vault payload must be a JSON/YAML object.")
    return payload


def _reject_unknown_keys(
    mapping: dict[str, Any], allowed: set[str], *, context: str
) -> None:
    unknown = sorted(set(mapping) - allowed)
    if unknown:
        raise click.ClickException(
            f"{context} has unsupported fields: {', '.join(unknown)}."
        )


def _validate_items(
    items: list[Any], model_type: type[BaseModel], *, label: str
) -> None:
    """Validate items locally without echoing secret input_value on errors."""
    for index, item in enumerate(items):
        if not isinstance(item, dict):
            raise click.ClickException(
                f"Credential vault {label} at index {index} must be an object."
            )
        try:
            model_type.model_validate(item)
        except ValidationError as exc:
            raise click.ClickException(
                f"Invalid credential vault {label} at index {index}: "
                f"{validation_message(exc)}"
            ) from exc


def _validate_mutation_set(
    mutations: dict[str, Any] | None,
    set_type: type[BaseModel],
    item_type: type[BaseModel],
    *,
    field_name: str,
    item_label: str,
) -> None:
    if mutations is None:
        return
    _reject_unknown_keys(
        mutations,
        {"add", "replace", "delete"},
        context=f"Credential vault patch field '{field_name}'",
    )
    try:
        set_type.model_validate(mutations)
    except ValidationError as exc:
        raise click.ClickException(
            f"Invalid credential vault patch '{field_name}': "
            f"{validation_message(exc)}"
        ) from exc
    for action in ("add", "replace"):
        entries = mutations.get(action)
        if entries is not None:
            _validate_items(entries, item_type, label=f"{field_name}.{action} {item_label}")


def _require_list(payload: dict[str, Any], key: str) -> list[Any]:
    value = payload.get(key)
    if not isinstance(value, list):
        raise click.ClickException(f"Credential vault payload field '{key}' must be a list.")
    return value


def _get_expected_revision(payload: dict[str, Any]) -> int | None:
    if "expectedRevision" in payload and "expected_revision" in payload:
        raise click.ClickException(
            "Credential vault patch payload cannot set both 'expectedRevision' and 'expected_revision'."
        )
    raw = (
        payload["expectedRevision"]
        if "expectedRevision" in payload
        else payload.get("expected_revision")
    )
    if raw is None:
        return None
    if type(raw) is not int:
        raise click.ClickException("Credential vault expectedRevision must be an integer.")
    return raw


def _optional_object(payload: dict[str, Any], key: str) -> dict[str, Any] | None:
    value = payload.get(key)
    if value is None:
        return None
    if not isinstance(value, dict):
        raise click.ClickException(f"Credential vault patch field '{key}' must be an object.")
    return value


@click.group("credential-vault", invoke_without_command=True)
@click.pass_context
def credential_vault_group(ctx: click.Context) -> None:
    """Manage sandbox-local Credential Vault state."""
    if ctx.invoked_subcommand is None:
        click.echo(ctx.get_help())


@credential_vault_group.command("create")
@click.argument("sandbox_id")
@click.option(
    "--file",
    "payload_file",
    required=True,
    help="JSON/YAML payload file, or '-' to read from stdin.",
)
@output_option("table", "json", "yaml")
@click.pass_obj
@handle_errors
def credential_vault_create(
    obj: ClientContext,
    sandbox_id: str,
    payload_file: str,
    output_format: str | None,
) -> None:
    """Create the initial Credential Vault state."""
    prepare_output(obj, output_format, allowed=("table", "json", "yaml"), fallback="table")
    payload = _read_payload(payload_file)
    _reject_unknown_keys(
        payload, {"credentials", "bindings"}, context="Credential vault payload"
    )
    credentials = _require_list(payload, "credentials")
    bindings = _require_list(payload, "bindings")
    _validate_items(credentials, Credential, label="credential")
    _validate_items(bindings, CredentialBinding, label="binding")

    sandbox = obj.connect_sandbox(sandbox_id)
    try:
        state = sandbox.credential_vault.create(
            credentials=credentials,
            bindings=bindings,
        )
        obj.output.print_model(state, title="Credential Vault")
    finally:
        sandbox.close()


@credential_vault_group.command("get")
@click.argument("sandbox_id")
@output_option("table", "json", "yaml")
@click.pass_obj
@handle_errors
def credential_vault_get(
    obj: ClientContext,
    sandbox_id: str,
    output_format: str | None,
) -> None:
    """Get sanitized Credential Vault state."""
    prepare_output(obj, output_format, allowed=("table", "json", "yaml"), fallback="table")
    sandbox = obj.connect_sandbox(sandbox_id)
    try:
        state = sandbox.credential_vault.get()
        obj.output.print_model(state, title="Credential Vault")
    finally:
        sandbox.close()


@credential_vault_group.command("patch")
@click.argument("sandbox_id")
@click.option(
    "--file",
    "payload_file",
    required=True,
    help="JSON/YAML mutation payload file, or '-' to read from stdin.",
)
@output_option("table", "json", "yaml")
@click.pass_obj
@handle_errors
def credential_vault_patch(
    obj: ClientContext,
    sandbox_id: str,
    payload_file: str,
    output_format: str | None,
) -> None:
    """Atomically mutate credentials and bindings."""
    prepare_output(obj, output_format, allowed=("table", "json", "yaml"), fallback="table")
    payload = _read_payload(payload_file)
    _reject_unknown_keys(
        payload,
        {"expectedRevision", "expected_revision", "credentials", "bindings"},
        context="Credential vault patch payload",
    )
    expected_revision = _get_expected_revision(payload)
    credentials = _optional_object(payload, "credentials")
    bindings = _optional_object(payload, "bindings")
    if credentials is None and bindings is None:
        raise click.ClickException(
            "Credential vault patch payload must include credentials or bindings."
        )
    _validate_mutation_set(
        credentials,
        CredentialMutationSet,
        Credential,
        field_name="credentials",
        item_label="credential",
    )
    _validate_mutation_set(
        bindings,
        CredentialBindingMutationSet,
        CredentialBinding,
        field_name="bindings",
        item_label="binding",
    )

    sandbox = obj.connect_sandbox(sandbox_id)
    try:
        state = sandbox.credential_vault.patch(
            expected_revision=expected_revision,
            credentials=credentials,
            bindings=bindings,
        )
        obj.output.print_model(state, title="Credential Vault")
    finally:
        sandbox.close()


@credential_vault_group.command("delete")
@click.argument("sandbox_id")
@output_option("table", "json", "yaml")
@click.pass_obj
@handle_errors
def credential_vault_delete(
    obj: ClientContext,
    sandbox_id: str,
    output_format: str | None,
) -> None:
    """Delete the sandbox-local Credential Vault."""
    prepare_output(obj, output_format, allowed=("table", "json", "yaml"), fallback="table")
    sandbox = obj.connect_sandbox(sandbox_id)
    try:
        sandbox.credential_vault.delete()
        obj.output.success_panel(
            {"sandbox_id": sandbox.id, "status": "deleted"},
            title="Credential Vault Deleted",
        )
    finally:
        sandbox.close()


@credential_vault_group.group("credential", invoke_without_command=True)
@click.pass_context
def credential_group(ctx: click.Context) -> None:
    """Inspect sanitized Credential Vault credential metadata."""
    if ctx.invoked_subcommand is None:
        click.echo(ctx.get_help())


@credential_group.command("list")
@click.argument("sandbox_id")
@output_option("table", "json", "yaml")
@click.pass_obj
@handle_errors
def credential_list(
    obj: ClientContext,
    sandbox_id: str,
    output_format: str | None,
) -> None:
    """List sanitized credential metadata."""
    prepare_output(obj, output_format, allowed=("table", "json", "yaml"), fallback="table")
    sandbox = obj.connect_sandbox(sandbox_id)
    try:
        credentials = sandbox.credential_vault.list_credentials()
        obj.output.print_models(
            credentials,
            columns=["name", "source_type", "revision"],
            title="Credential Vault Credentials",
        )
    finally:
        sandbox.close()


@credential_group.command("get")
@click.argument("sandbox_id")
@click.argument("credential_name")
@output_option("table", "json", "yaml")
@click.pass_obj
@handle_errors
def credential_get(
    obj: ClientContext,
    sandbox_id: str,
    credential_name: str,
    output_format: str | None,
) -> None:
    """Get sanitized metadata for one credential."""
    prepare_output(obj, output_format, allowed=("table", "json", "yaml"), fallback="table")
    sandbox = obj.connect_sandbox(sandbox_id)
    try:
        credential = sandbox.credential_vault.get_credential(credential_name)
        obj.output.print_model(credential, title="Credential Vault Credential")
    finally:
        sandbox.close()


@credential_vault_group.group("binding", invoke_without_command=True)
@click.pass_context
def binding_group(ctx: click.Context) -> None:
    """Inspect sanitized Credential Vault binding metadata."""
    if ctx.invoked_subcommand is None:
        click.echo(ctx.get_help())


@binding_group.command("list")
@click.argument("sandbox_id")
@output_option("table", "json", "yaml")
@click.pass_obj
@handle_errors
def binding_list(
    obj: ClientContext,
    sandbox_id: str,
    output_format: str | None,
) -> None:
    """List sanitized binding metadata."""
    prepare_output(obj, output_format, allowed=("table", "json", "yaml"), fallback="table")
    sandbox = obj.connect_sandbox(sandbox_id)
    try:
        bindings = sandbox.credential_vault.list_bindings()
        obj.output.print_models(
            bindings,
            columns=["name", "revision", "match", "auth"],
            title="Credential Vault Bindings",
        )
    finally:
        sandbox.close()


@binding_group.command("get")
@click.argument("sandbox_id")
@click.argument("binding_name")
@output_option("table", "json", "yaml")
@click.pass_obj
@handle_errors
def binding_get(
    obj: ClientContext,
    sandbox_id: str,
    binding_name: str,
    output_format: str | None,
) -> None:
    """Get sanitized metadata for one binding."""
    prepare_output(obj, output_format, allowed=("table", "json", "yaml"), fallback="table")
    sandbox = obj.connect_sandbox(sandbox_id)
    try:
        binding = sandbox.credential_vault.get_binding(binding_name)
        obj.output.print_model(binding, title="Credential Vault Binding")
    finally:
        sandbox.close()
