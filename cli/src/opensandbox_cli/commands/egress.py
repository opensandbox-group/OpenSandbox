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

"""Runtime egress policy commands."""

from __future__ import annotations

import click
from opensandbox.models.sandboxes import NetworkRule
from pydantic import ValidationError

from opensandbox_cli.client import ClientContext
from opensandbox_cli.utils import (
    handle_errors,
    load_json_file,
    output_option,
    prepare_output,
    validation_message,
)


def _parse_rule(value: str) -> NetworkRule:
    """Parse ACTION=TARGET into a NetworkRule."""
    action, sep, target = value.partition("=")
    if not sep or not target.strip():
        raise click.BadParameter(
            f"Invalid rule '{value}'. Use ACTION=TARGET, for example allow=pypi.org."
        )
    action = action.strip().lower()
    target = target.strip()
    if action not in ("allow", "deny"):
        raise click.BadParameter(
            f"Invalid rule action '{action}'. Use allow or deny."
        )
    try:
        return NetworkRule(action=action, target=target)
    except ValidationError as exc:
        raise click.BadParameter(validation_message(exc)) from exc


@click.group("egress", invoke_without_command=True)
@click.pass_context
def egress_group(ctx: click.Context) -> None:
    """Manage runtime egress policy for a sandbox."""
    if ctx.invoked_subcommand is None:
        click.echo(ctx.get_help())


@egress_group.command("get")
@click.argument("sandbox_id")
@output_option("table", "json", "yaml")
@click.pass_obj
@handle_errors
def egress_get(obj: ClientContext, sandbox_id: str, output_format: str | None) -> None:
    """Get the current egress policy."""
    prepare_output(obj, output_format, allowed=("table", "json", "yaml"), fallback="table")
    sandbox = obj.connect_sandbox(sandbox_id)
    try:
        policy = sandbox.get_egress_policy()
        obj.output.print_model(policy, title="Egress Policy")
    finally:
        sandbox.close()


@egress_group.command("patch")
@click.argument("sandbox_id")
@click.option(
    "--rule",
    "rules",
    multiple=True,
    help="Patch rule in ACTION=TARGET form. Repeatable, e.g. --rule allow=pypi.org.",
)
@click.option(
    "--rules-file",
    type=click.Path(exists=True, dir_okay=False),
    help="JSON array of network rules, including IP/CIDR port scopes or port-only rules. Cannot be combined with --rule.",
)
@output_option("table", "json", "yaml")
@click.pass_obj
@handle_errors
def egress_patch(
    obj: ClientContext,
    sandbox_id: str,
    rules: tuple[str, ...],
    rules_file: str | None,
    output_format: str | None,
) -> None:
    """Patch runtime egress rules with merge semantics."""
    prepare_output(obj, output_format, allowed=("table", "json", "yaml"), fallback="table")
    if bool(rules) == bool(rules_file):
        raise click.UsageError("Provide either --rule or --rules-file, but not both.")
    if rules_file:
        data = load_json_file(rules_file, "rules file")
        if not isinstance(data, list) or not data:
            raise click.ClickException("Rules file must contain a non-empty JSON array.")
        parsed_rules = []
        for index, item in enumerate(data):
            try:
                parsed_rules.append(NetworkRule.model_validate(item))
            except ValidationError as exc:
                raise click.ClickException(
                    f"Invalid rule at index {index} in rules file '{rules_file}': "
                    f"{validation_message(exc)}"
                ) from exc
    else:
        parsed_rules = [_parse_rule(rule) for rule in rules]
    sandbox = obj.connect_sandbox(sandbox_id)
    try:
        sandbox.patch_egress_rules(parsed_rules)
        obj.output.success_panel(
            {
                "sandbox_id": sandbox.id,
                "patched_rules": [rule.model_dump(mode="json") for rule in parsed_rules],
            },
            title="Egress Policy Patched",
        )
    finally:
        sandbox.close()
