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
from pathlib import Path

import click
import pytest
from click.testing import CliRunner

from opensandbox_cli import main as cli_main
from opensandbox_cli.config import (
    DEFAULT_CONFIG_TEMPLATE,
    init_config_file,
    load_config_file,
    resolve_config,
)


class TestLoadConfigFile:
    def test_returns_empty_when_file_missing(self, tmp_path: Path) -> None:
        result = load_config_file(tmp_path / "nonexistent.toml")
        assert result == {}

    def test_parses_all_sections(self, tmp_path: Path) -> None:
        cfg = tmp_path / "config.toml"
        cfg.write_text(
            '[connection]\napi_key = "k"\n\n'
            '[output]\ncolor = false\n\n'
            '[defaults]\nimage = "alpine"\ntimeout = "5m"\n'
        )
        result = load_config_file(cfg)
        assert result["output"]["color"] is False
        assert result["defaults"]["image"] == "alpine"
        assert result["defaults"]["timeout"] == "5m"


class TestResolveConfig:
    def test_defaults_when_nothing_configured(self, tmp_path: Path) -> None:
        cfg_path = tmp_path / "empty.toml"
        cfg_path.write_text("")
        result = resolve_config(config_path=cfg_path)
        assert result["api_key"] is None
        assert result["domain"] is None
        assert result["protocol"] == "http"
        assert result["request_timeout"] == 30
        assert result["use_server_proxy"] is False
        assert result["color"] is True

    def test_file_values_override_defaults(self, tmp_path: Path) -> None:
        cfg = tmp_path / "config.toml"
        cfg.write_text(
            '[connection]\napi_key = "file-key"\ndomain = "file.host"\n'
            'protocol = "https"\nrequest_timeout = 60\nuse_server_proxy = true\n\n'
            '[output]\ncolor = false\n\n'
            '[defaults]\nimage = "node:20"\ntimeout = "15m"\n'
        )
        result = resolve_config(config_path=cfg)
        assert result["api_key"] == "file-key"
        assert result["domain"] == "file.host"
        assert result["protocol"] == "https"
        assert result["request_timeout"] == 60
        assert result["use_server_proxy"] is True
        assert result["color"] is False
        assert result["default_image"] == "node:20"
        assert result["default_timeout"] == "15m"

    @pytest.mark.parametrize(("raw", "expected"), [("2.9", 30), ("0.9", 30), ("2.0", 2)])
    def test_file_timeout_is_not_truncated(
        self, tmp_path: Path, monkeypatch: pytest.MonkeyPatch, raw: str, expected: int
    ) -> None:
        monkeypatch.delenv("OPEN_SANDBOX_REQUEST_TIMEOUT", raising=False)
        cfg = tmp_path / "config.toml"
        cfg.write_text(f"[connection]\nrequest_timeout = {raw}\n")
        assert resolve_config(config_path=cfg)["request_timeout"] == expected

    def test_env_overrides_file(self, tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
        cfg = tmp_path / "config.toml"
        cfg.write_text('[connection]\napi_key = "file-key"\ndomain = "file.host"\n')

        monkeypatch.setenv("OPEN_SANDBOX_API_KEY", "env-key")
        monkeypatch.setenv("OPEN_SANDBOX_DOMAIN", "env.host")
        monkeypatch.setenv("OPEN_SANDBOX_PROTOCOL", "https")
        monkeypatch.setenv("OPEN_SANDBOX_REQUEST_TIMEOUT", "120")
        monkeypatch.setenv("OPEN_SANDBOX_USE_SERVER_PROXY", "true")

        result = resolve_config(config_path=cfg)
        assert result["api_key"] == "env-key"
        assert result["domain"] == "env.host"
        assert result["protocol"] == "https"
        assert result["request_timeout"] == 120
        assert result["use_server_proxy"] is True

    def test_cli_overrides_everything(self, tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
        cfg = tmp_path / "config.toml"
        cfg.write_text('[connection]\napi_key = "file-key"\n')
        monkeypatch.setenv("OPEN_SANDBOX_API_KEY", "env-key")

        result = resolve_config(
            cli_api_key="cli-key",
            cli_domain="cli.host",
            cli_protocol="https",
            cli_timeout=999,
            cli_use_server_proxy=True,
            config_path=cfg,
        )
        assert result["api_key"] == "cli-key"
        assert result["domain"] == "cli.host"
        assert result["protocol"] == "https"
        assert result["request_timeout"] == 999
        assert result["use_server_proxy"] is True

    def test_numeric_file_scalars_stay_strings(self, tmp_path: Path) -> None:
        cfg = tmp_path / "config.toml"
        cfg.write_text(
            "[connection]\napi_key = 1234567890\ndomain = 12345\n\n"
            "[defaults]\ntimeout = 300\n"
        )
        result = resolve_config(config_path=cfg)
        # A numeric-looking string field must not become an int.
        assert result["api_key"] == "1234567890"
        assert result["domain"] == "12345"
        assert result["default_timeout"] == "300"

    def test_protocol_is_normalized_and_validated(
        self, tmp_path: Path, monkeypatch: pytest.MonkeyPatch
    ) -> None:
        cfg = tmp_path / "config.toml"
        cfg.write_text('[connection]\nprotocol = "HTTPS"\n')
        assert resolve_config(config_path=cfg)["protocol"] == "https"

        monkeypatch.setenv("OPEN_SANDBOX_PROTOCOL", "ftp")
        with pytest.raises(click.ClickException, match="Protocol must be 'http' or 'https'"):
            resolve_config(config_path=cfg)

    def test_default_config_path_follows_runtime_home(
        self, tmp_path: Path, monkeypatch: pytest.MonkeyPatch
    ) -> None:
        monkeypatch.setenv("HOME", str(tmp_path))
        monkeypatch.setenv("USERPROFILE", str(tmp_path))
        written = init_config_file()
        assert written == tmp_path / ".opensandbox" / "config.toml"
        written.write_text('[connection]\ndomain = "home.host"\n', encoding="utf-8")
        assert load_config_file()["connection"]["domain"] == "home.host"

    @pytest.mark.parametrize(
        ("var_name", "raw", "match"),
        [
            ("OPEN_SANDBOX_REQUEST_TIMEOUT", "abc", "positive whole number"),
            ("OPEN_SANDBOX_REQUEST_TIMEOUT", "0", "positive number of seconds"),
            ("OPEN_SANDBOX_USE_SERVER_PROXY", "maybe", "must be a boolean"),
        ],
    )
    def test_invalid_env_vars_fail_loudly(
        self,
        tmp_path: Path,
        monkeypatch: pytest.MonkeyPatch,
        var_name: str,
        raw: str,
        match: str,
    ) -> None:
        cfg = tmp_path / "empty.toml"
        cfg.write_text("", encoding="utf-8")
        monkeypatch.setenv(var_name, raw)
        with pytest.raises(click.ClickException, match=match):
            resolve_config(config_path=cfg)

    def test_cli_flags_override_invalid_env_vars(
        self, tmp_path: Path, monkeypatch: pytest.MonkeyPatch
    ) -> None:
        cfg = tmp_path / "empty.toml"
        cfg.write_text("", encoding="utf-8")
        monkeypatch.setenv("OPEN_SANDBOX_REQUEST_TIMEOUT", "bad")
        monkeypatch.setenv("OPEN_SANDBOX_USE_SERVER_PROXY", "bad")

        result = resolve_config(
            cli_timeout=45, cli_use_server_proxy=False, config_path=cfg
        )
        assert result["request_timeout"] == 45
        assert result["use_server_proxy"] is False

    @pytest.mark.parametrize(
        ("var_name", "flag", "key", "expected"),
        [
            ("OPEN_SANDBOX_REQUEST_TIMEOUT", ["--request-timeout", "45"], "request_timeout", 45),
            ("OPEN_SANDBOX_USE_SERVER_PROXY", ["--no-use-server-proxy"], "use_server_proxy", False),
        ],
    )
    def test_config_show_cli_flag_overrides_invalid_env_var(
        self,
        tmp_path: Path,
        monkeypatch: pytest.MonkeyPatch,
        var_name: str,
        flag: list[str],
        key: str,
        expected: object,
    ) -> None:
        cfg = tmp_path / "empty.toml"
        cfg.write_text("", encoding="utf-8")
        monkeypatch.setenv(var_name, "bad")
        result = CliRunner().invoke(
            cli_main.cli,
            ["--config", str(cfg), *flag, "config", "show", "-o", "json"],
        )
        assert result.exit_code == 0, result.output
        assert json.loads(result.stdout)[key] == expected

    @pytest.fixture()
    def skills_list_config(self, tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> Path:
        cfg = tmp_path / "empty.toml"
        cfg.write_text("", encoding="utf-8")
        for name in (
            "OPEN_SANDBOX_API_KEY",
            "OPEN_SANDBOX_DOMAIN",
            "OPEN_SANDBOX_PROTOCOL",
            "OPEN_SANDBOX_REQUEST_TIMEOUT",
            "OPEN_SANDBOX_USE_SERVER_PROXY",
        ):
            monkeypatch.delenv(name, raising=False)
        monkeypatch.setattr("opensandbox_cli.commands.skills._TARGETS", {})
        return cfg

    @pytest.mark.parametrize(
        ("var_name", "flag"),
        [
            ("OPEN_SANDBOX_REQUEST_TIMEOUT", ["--request-timeout", "45"]),
            ("OPEN_SANDBOX_USE_SERVER_PROXY", ["--no-use-server-proxy"]),
        ],
    )
    def test_skills_list_cli_flag_overrides_invalid_env_var(
        self,
        runner: CliRunner,
        skills_list_config: Path,
        monkeypatch: pytest.MonkeyPatch,
        var_name: str,
        flag: list[str],
    ) -> None:
        monkeypatch.setenv(var_name, "bad")
        result = runner.invoke(
            cli_main.cli,
            ["--config", str(skills_list_config), *flag, "skills", "list", "-o", "json"],
        )
        assert result.exit_code == 0, result.output
        skills = json.loads(result.stdout)["skills"]
        assert isinstance(skills, list) and skills

    @pytest.mark.parametrize(
        ("flag", "var_name", "reason"),
        [
            (["--request-timeout", "45"], "OPEN_SANDBOX_USE_SERVER_PROXY", "must be a boolean"),
            (["--no-use-server-proxy"], "OPEN_SANDBOX_REQUEST_TIMEOUT", "positive whole number"),
        ],
    )
    def test_skills_list_still_validates_unoverridden_env_var(
        self,
        runner: CliRunner,
        skills_list_config: Path,
        monkeypatch: pytest.MonkeyPatch,
        flag: list[str],
        var_name: str,
        reason: str,
    ) -> None:
        monkeypatch.setenv("OPEN_SANDBOX_REQUEST_TIMEOUT", "bad")
        monkeypatch.setenv("OPEN_SANDBOX_USE_SERVER_PROXY", "bad")
        result = runner.invoke(
            cli_main.cli,
            ["--config", str(skills_list_config), *flag, "skills", "list", "-o", "json"],
        )
        assert result.exit_code == 1, result.output
        assert var_name in result.stderr
        assert reason in result.stderr


class TestInitConfigFile:
    def test_creates_default_config(self, tmp_path: Path) -> None:
        cfg_path = tmp_path / ".opensandbox" / "config.toml"
        result = init_config_file(cfg_path)
        assert result == cfg_path
        assert cfg_path.exists()
        content = cfg_path.read_text()
        assert "[connection]" in content
        assert "[output]" in content
        assert "[defaults]" in content

    def test_force_overwrites(self, tmp_path: Path) -> None:
        cfg_path = tmp_path / "config.toml"
        cfg_path.write_text("old content")
        init_config_file(cfg_path, force=True)
        assert cfg_path.read_text() == DEFAULT_CONFIG_TEMPLATE

    def test_creates_parent_directories(self, tmp_path: Path) -> None:
        cfg_path = tmp_path / "a" / "b" / "c" / "config.toml"
        init_config_file(cfg_path)
        assert cfg_path.exists()


# config set — key and value validation


class TestConfigSet:
    def _invoke_set(self, cfg: Path, key: str, value: str):
        return CliRunner().invoke(
            cli_main.cli, ["--config", str(cfg), "config", "set", key, value]
        )

    @pytest.mark.parametrize("output_format", ["table", "json", "yaml"])
    def test_api_key_is_stored_verbatim_and_masked_in_output(
        self, tmp_path: Path, output_format: str
    ) -> None:
        cfg = tmp_path / "config.toml"
        init_config_file(cfg)
        result = CliRunner().invoke(
            cli_main.cli,
            ["--config", str(cfg), "config", "set", "connection.api_key", "007123",
             "-o", output_format],
        )
        assert result.exit_code == 0
        assert load_config_file(cfg)["connection"]["api_key"] == "007123"
        assert "007123" not in result.output
        assert "Set connection.api_key = 00**23" in result.output

    def test_protocol_is_normalized_to_lowercase(self, tmp_path: Path) -> None:
        cfg = tmp_path / "config.toml"
        init_config_file(cfg)
        result = self._invoke_set(cfg, "connection.protocol", "HTTPS")
        assert result.exit_code == 0
        assert load_config_file(cfg)["connection"]["protocol"] == "https"

    def test_invalid_protocol_is_rejected(self, tmp_path: Path) -> None:
        cfg = tmp_path / "config.toml"
        init_config_file(cfg)
        result = self._invoke_set(cfg, "connection.protocol", "ftp")
        assert result.exit_code == 1
        assert "Protocol must be 'http' or 'https'" in result.stderr
        assert "protocol" not in load_config_file(cfg)["connection"]

    def test_request_timeout_is_stored_as_int(self, tmp_path: Path) -> None:
        cfg = tmp_path / "config.toml"
        init_config_file(cfg)
        result = self._invoke_set(cfg, "connection.request_timeout", "45")
        assert result.exit_code == 0
        assert load_config_file(cfg)["connection"]["request_timeout"] == 45

    def test_non_numeric_request_timeout_is_rejected(self, tmp_path: Path) -> None:
        cfg = tmp_path / "config.toml"
        init_config_file(cfg)
        result = self._invoke_set(cfg, "connection.request_timeout", "abc")
        assert result.exit_code == 1
        assert "Must be a positive whole number" in result.stderr

    @pytest.mark.parametrize(
        "raw", ["1.00000000000000001", "1e1000000", "9223372036854775808", "1__0"]
    )
    def test_invalid_timeout_does_not_modify_config(self, tmp_path: Path, raw: str) -> None:
        cfg = tmp_path / "config.toml"
        init_config_file(cfg)
        before = cfg.read_bytes()

        result = self._invoke_set(cfg, "connection.request_timeout", raw)

        assert result.exit_code == 1
        assert "Must be a positive whole number" in result.stderr
        assert cfg.read_bytes() == before

    def test_large_integral_decimal_timeout_is_stored_exactly(self, tmp_path: Path) -> None:
        cfg = tmp_path / "config.toml"
        init_config_file(cfg)

        result = self._invoke_set(cfg, "connection.request_timeout", "9007199254740993.0")

        assert result.exit_code == 0
        assert load_config_file(cfg)["connection"]["request_timeout"] == 9007199254740993

    def test_zero_request_timeout_is_rejected_cli(self, tmp_path: Path) -> None:
        cfg = tmp_path / "config.toml"
        init_config_file(cfg)
        result = self._invoke_set(cfg, "connection.request_timeout", "0")
        assert result.exit_code == 1
        assert "Must be a positive whole number" in result.stderr
        assert "request_timeout" not in load_config_file(cfg)["connection"]

    @pytest.mark.parametrize("raw", ["-5", "0", "-1e2"])
    def test_non_positive_request_timeout_is_rejected(
        self, monkeypatch: pytest.MonkeyPatch, raw: str
    ) -> None:
        from opensandbox_cli.commands import config_cmd

        monkeypatch.setattr(
            config_cmd,
            "CONFIG_VALUE_KINDS",
            {"connection.request_timeout": "int"},
        )
        with pytest.raises(click.ClickException, match="positive whole number"):
            config_cmd._validated_config_value("connection.request_timeout", raw)

    def test_unsupported_value_kind_fails_loudly(
        self, monkeypatch: pytest.MonkeyPatch
    ) -> None:
        from opensandbox_cli.commands import config_cmd

        monkeypatch.setattr(
            config_cmd,
            "CONFIG_VALUE_KINDS",
            {"connection.api_key": "bogus-kind"},
        )
        with pytest.raises(click.ClickException, match="Unsupported value kind"):
            config_cmd._validated_config_value("connection.api_key", "secret")

    def test_scientific_notation_timeout_resolves_as_int(self, tmp_path: Path) -> None:
        cfg = tmp_path / "config.toml"
        init_config_file(cfg)
        result = self._invoke_set(cfg, "connection.request_timeout", "1e2")
        assert result.exit_code == 0
        assert resolve_config(config_path=cfg)["request_timeout"] == 100

    @pytest.mark.parametrize(
        ("raw", "stored"),
        [
            ("true", True),
            ("FALSE", False),
            ("on", True),
            ("0", False),
            ("1e0", True),
            ("0.0", False),
        ],
    )
    def test_bool_keys_accept_bool_spellings(
        self, tmp_path: Path, raw: str, stored: bool
    ) -> None:
        cfg = tmp_path / "config.toml"
        init_config_file(cfg)
        result = self._invoke_set(cfg, "output.color", raw)
        assert result.exit_code == 0
        assert load_config_file(cfg)["output"]["color"] is stored

    @pytest.mark.parametrize("raw", ["1e-999", "1.00000000000000001", "1__0e-1", "NaN"])
    def test_invalid_numeric_bool_preserves_config(self, tmp_path: Path, raw: str) -> None:
        cfg = tmp_path / "config.toml"
        init_config_file(cfg)
        before = cfg.read_bytes()

        result = self._invoke_set(cfg, "output.color", raw)

        assert result.exit_code == 1
        assert "Must be a boolean" in result.stderr
        assert cfg.read_bytes() == before

    def test_bool_key_rejects_other_text(self, tmp_path: Path) -> None:
        cfg = tmp_path / "config.toml"
        init_config_file(cfg)
        result = self._invoke_set(cfg, "output.color", "maybe")
        assert result.exit_code == 1
        assert "Must be a boolean" in result.stderr

    @pytest.mark.parametrize("raw", ["1h30m", "90s", "60s", "1m", "60", "none"])
    def test_default_timeout_accepts_duration_or_none(
        self, tmp_path: Path, raw: str
    ) -> None:
        cfg = tmp_path / "config.toml"
        init_config_file(cfg)
        result = self._invoke_set(cfg, "defaults.timeout", raw)
        assert result.exit_code == 0
        assert load_config_file(cfg)["defaults"]["timeout"] == raw

    @pytest.mark.parametrize("raw", ["0s", "30s", "59", "59s"])
    def test_default_timeout_below_server_minimum_is_rejected(
        self, tmp_path: Path, raw: str
    ) -> None:
        cfg = tmp_path / "config.toml"
        init_config_file(cfg)
        assert self._invoke_set(cfg, "defaults.timeout", "10m").exit_code == 0
        before = cfg.read_text(encoding="utf-8")
        result = self._invoke_set(cfg, "defaults.timeout", raw)
        assert result.exit_code == 1
        assert "at least 60s" in result.stderr
        assert cfg.read_text(encoding="utf-8") == before

    def test_default_timeout_rejects_other_text(self, tmp_path: Path) -> None:
        cfg = tmp_path / "config.toml"
        init_config_file(cfg)
        result = self._invoke_set(cfg, "defaults.timeout", "abc")
        assert result.exit_code == 1
        assert "Use format like 10m" in result.stderr

    def test_unknown_section_is_rejected(self, tmp_path: Path) -> None:
        cfg = tmp_path / "config.toml"
        init_config_file(cfg)
        result = self._invoke_set(cfg, "garbage.key", "value")
        assert result.exit_code == 1
        assert "Unknown config key 'garbage.key'" in result.stderr

    def test_unknown_field_is_rejected_with_known_keys(self, tmp_path: Path) -> None:
        cfg = tmp_path / "config.toml"
        init_config_file(cfg)
        result = self._invoke_set(cfg, "connection.nonexistent", "value")
        assert result.exit_code == 1
        assert "Unknown config key 'connection.nonexistent'" in result.stderr
        assert "connection.domain" in result.stderr

    def test_set_requires_existing_config_file(self, tmp_path: Path) -> None:
        cfg = tmp_path / "config.toml"
        result = self._invoke_set(cfg, "connection.domain", "localhost:9090")
        assert result.exit_code == 1
        assert "Run 'osb config init' first" in result.stderr
