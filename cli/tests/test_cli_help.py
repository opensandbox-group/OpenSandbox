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

import pytest
from click.testing import CliRunner

from opensandbox_cli.main import cli


def test_resume_help_distinguishes_lifetime_from_readiness(runner: CliRunner) -> None:
    result = runner.invoke(cli, ["sandbox", "resume", "--help"])
    assert result.exit_code == 0
    assert "--timeout" in result.output
    assert "--resume-timeout" in result.output


class TestRootCLI:
    def test_help_lists_options_and_commands(self, runner: CliRunner) -> None:
        result = runner.invoke(cli, ["--help"])
        assert result.exit_code == 0
        assert "OpenSandbox CLI" in result.output
        assert "--request-timeout" in result.output
        assert "--timeout" not in result.output
        for cmd in (
            "sandbox",
            "template",
            "snapshot",
            "command",
            "terminal",
            "file",
            "egress",
            "credential-vault",
            "config",
            "diagnostics",
            "skills",
        ):
            assert cmd in result.output

    def test_version(self, runner: CliRunner) -> None:
        result = runner.invoke(cli, ["--version"])
        assert result.exit_code == 0
        assert "opensandbox" in result.output


class TestSandboxHelp:
    def test_create_help_describes_minimum_lifetime(self, runner: CliRunner) -> None:
        result = runner.invoke(cli, ["sandbox", "create", "--help"])
        assert result.exit_code == 0
        assert "at least 60 seconds" in " ".join(result.output.split())

    def test_create_help_describes_template_env(self, runner: CliRunner) -> None:
        result = runner.invoke(cli, ["sandbox", "create", "--help"])
        assert result.exit_code == 0
        help_text = " ".join(result.output.split())
        assert "--env" in help_text
        assert "With --template, requires --extension bootstrap.execd.runtime-init=enable" in help_text
        assert "without restarting the entrypoint" in help_text

    def test_create_help_lists_snapshot_resource_option(self, runner: CliRunner) -> None:
        result = runner.invoke(cli, ["sandbox", "create", "--help"])
        assert result.exit_code == 0
        assert "--inherit-snapshot-resources" in result.output

    def test_create_help_distinguishes_resource_requests(self, runner: CliRunner) -> None:
        result = runner.invoke(cli, ["sandbox", "create", "--help"])
        assert result.exit_code == 0
        assert "--resource-request KEY=VALUE" in result.output
        assert "Kubernetes" in result.output
        assert "the last value wins" in " ".join(result.output.split())

    def test_sandbox_help(self, runner: CliRunner) -> None:
        result = runner.invoke(cli, ["sandbox", "--help"])
        assert result.exit_code == 0
        for subcmd in ("create", "list", "get", "kill", "pause", "resume", "renew", "endpoint", "health", "metrics"):
            assert subcmd in result.output


class TestTemplateAndSnapshotHelp:
    def test_template_create_help_describes_oci_destination(self, runner: CliRunner) -> None:
        result = runner.invoke(cli, ["template", "create", "--help"])
        assert result.exit_code == 0
        assert "oci://registry/repository" in result.output
        assert "no tag or digest" in " ".join(result.output.split())

    def test_snapshot_create_help_lists_mode_option(self, runner: CliRunner) -> None:
        result = runner.invoke(cli, ["snapshot", "create", "--help"])
        assert result.exit_code == 0
        assert "--mode" in result.output
        assert "rootfsOnly" in result.output

    @pytest.mark.parametrize("group", ["template", "snapshot"])
    def test_group_help_lists_subcommands(self, runner: CliRunner, group: str) -> None:
        result = runner.invoke(cli, [group, "--help"])
        assert result.exit_code == 0
        for subcmd in ("create", "get", "list", "delete"):
            assert subcmd in result.output


class TestCommandHelp:
    def test_command_help(self, runner: CliRunner) -> None:
        result = runner.invoke(cli, ["command", "--help"])
        assert result.exit_code == 0
        for subcmd in ("run", "status", "logs", "wait", "interrupt", "session"):
            assert subcmd in result.output

    def test_command_wait_help(self, runner: CliRunner) -> None:
        result = runner.invoke(cli, ["command", "wait", "--help"])
        assert result.exit_code == 0
        assert "SANDBOX_ID EXECUTION_ID" in result.output
        assert "--cursor" in result.output
        assert "--timeout" in result.output
        assert "local" in result.output

    @pytest.mark.parametrize("args", [["run"], ["session", "run"]])
    def test_foreground_run_help_describes_exit_code(
        self, runner: CliRunner, args: list[str]
    ) -> None:
        result = runner.invoke(cli, ["command", *args, "--help"])
        assert result.exit_code == 0
        assert "exit code, or 1 when there is none" in " ".join(result.output.split())

    def test_command_session_help(self, runner: CliRunner) -> None:
        result = runner.invoke(cli, ["command", "session", "--help"])
        assert result.exit_code == 0
        for subcmd in ("create", "run", "delete"):
            assert subcmd in result.output


class TestFileHelp:
    def test_cat_help_describes_line_range(self, runner: CliRunner) -> None:
        result = runner.invoke(cli, ["file", "cat", "--help"])
        assert result.exit_code == 0
        assert "--offset" in result.output
        assert "1-based" in result.output
        assert "--limit" in result.output

    def test_file_help(self, runner: CliRunner) -> None:
        result = runner.invoke(cli, ["file", "--help"])
        assert result.exit_code == 0
        for subcmd in ("cat", "write", "upload", "download", "rm", "mv", "mkdir", "rmdir", "search", "info", "chmod", "replace"):
            assert subcmd in result.output


class TestTerminalHelp:
    def test_terminal_help(self, runner: CliRunner) -> None:
        result = runner.invoke(cli, ["terminal", "--help"])
        assert result.exit_code == 0
        assert "SANDBOX_ID" in result.output
        assert "--workdir" in result.output
        assert "~." in result.output
        assert "~~" in result.output


class TestEgressHelp:
    def test_egress_help(self, runner: CliRunner) -> None:
        result = runner.invoke(cli, ["egress", "--help"])
        assert result.exit_code == 0
        for subcmd in ("get", "patch"):
            assert subcmd in result.output


class TestCredentialVaultHelp:
    def test_credential_vault_help(self, runner: CliRunner) -> None:
        result = runner.invoke(cli, ["credential-vault", "--help"])
        assert result.exit_code == 0
        for subcmd in ("create", "get", "patch", "delete", "credential", "binding"):
            assert subcmd in result.output

    @pytest.mark.parametrize("group", ["credential", "binding"])
    def test_credential_vault_subgroup_help(self, runner: CliRunner, group: str) -> None:
        result = runner.invoke(cli, ["credential-vault", group, "--help"])
        assert result.exit_code == 0
        for subcmd in ("list", "get"):
            assert subcmd in result.output


class TestConfigHelp:
    def test_config_help(self, runner: CliRunner) -> None:
        result = runner.invoke(cli, ["config", "--help"])
        assert result.exit_code == 0
        for subcmd in ("init", "show", "set"):
            assert subcmd in result.output


class TestDiagnosticsHelp:
    def test_context_help(self, runner: CliRunner) -> None:
        result = runner.invoke(cli, ["diagnostics", "context", "--help"])
        assert result.exit_code == 0
        assert "SANDBOX_ID" in result.output
        assert "--output" in result.output

    def test_diagnostics_help_documents_scopes(self, runner: CliRunner) -> None:
        logs = runner.invoke(cli, ["diagnostics", "logs", "--help"])
        events = runner.invoke(cli, ["diagnostics", "events", "--help"])
        assert logs.exit_code == 0
        assert events.exit_code == 0
        assert "--scope" in logs.output
        assert "container" in logs.output
        assert "content URL" in logs.output
        assert "lifecycle" not in logs.output
        assert "--scope" in events.output
        assert "runtime" in events.output
        assert "content URL" in events.output
        assert "lifecycle" not in events.output


class TestSkillsHelp:
    def test_skills_help(self, runner: CliRunner) -> None:
        result = runner.invoke(cli, ["skills", "--help"])
        assert result.exit_code == 0
        for subcmd in ("install", "show", "list", "uninstall"):
            assert subcmd in result.output
