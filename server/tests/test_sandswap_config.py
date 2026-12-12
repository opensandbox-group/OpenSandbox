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

"""Config validation for the sandswap runtime ([sandswap], OSEP-0037)."""

import base64
import json
from typing import Any

import pytest
from pydantic import ValidationError

from opensandbox_server.config import (
    AppConfig,
    ExecdConfig,
    RuntimeConfig,
    SandswapRuntimeConfig,
    SecureRuntimeConfig,
    ServerConfig,
    KubernetesRuntimeConfig,
    TenantsConfig,
)
from opensandbox_server.tenants import validate_tenant_config


def _sandswap_config(**overrides) -> AppConfig:
    sections: dict[str, Any] = {
        "server": ServerConfig(),
        "runtime": RuntimeConfig(type="sandswap"),
        "sandswap": SandswapRuntimeConfig(
            gateway_url="http://sandswap.local:3100",
            agent_id="agent-1",
            default_template="ubuntu:24.04",
        ),
    }
    sections.update(overrides)
    return AppConfig.model_validate(sections)


def test_sandswap_runtime_needs_no_execd_image() -> None:
    config = _sandswap_config()
    assert config.runtime.type == "sandswap"
    assert config.sandswap is not None
    assert config.sandswap.mode == "overlay"
    assert config.sandswap.adapter_endpoint == "127.0.0.1:8080"


def test_sandswap_requires_its_block() -> None:
    with pytest.raises(ValidationError, match=r"\[sandswap\] block is required"):
        AppConfig(
            server=ServerConfig(),
            runtime=RuntimeConfig(type="sandswap"),
        )


@pytest.mark.parametrize(
    "override",
    [
        {"kubernetes": KubernetesRuntimeConfig()},
        {"secure_runtime": SecureRuntimeConfig(type="kata", docker_runtime="kata-runtime")},
    ],
)
def test_sandswap_rejects_pod_runtime_blocks(override) -> None:
    with pytest.raises(ValidationError, match="must be omitted when runtime.type = 'sandswap'"):
        _sandswap_config(**override)


def test_docker_still_requires_execd_image() -> None:
    with pytest.raises(ValidationError, match="runtime.execd_image is required"):
        AppConfig(server=ServerConfig(), runtime=RuntimeConfig(type="docker"))


def test_sandswap_allows_execd_auth_signing_key(tmp_path) -> None:
    config = _sandswap_config(execd=ExecdConfig(auth_signing_key_file=str(tmp_path / "keys.json")))
    assert config.execd is not None


def test_docker_still_rejects_execd_auth_signing_key(tmp_path) -> None:
    with pytest.raises(ValidationError, match="auth_signing_key_file is only supported"):
        AppConfig(
            server=ServerConfig(),
            runtime=RuntimeConfig(type="docker", execd_image="opensandbox/execd:test"),
            execd=ExecdConfig(auth_signing_key_file=str(tmp_path / "keys.json")),
        )


def test_sandswap_rejects_tenants() -> None:
    config = _sandswap_config(tenants=TenantsConfig(provider="file"))
    with pytest.raises(ValueError, match="not supported by the sandswap runtime"):
        validate_tenant_config(config)


@pytest.mark.parametrize("ref", ["ubuntu/24.04", "..", "a\\b", " "])
def test_sandswap_rejects_template_refs_with_path_tokens(ref) -> None:
    with pytest.raises(ValidationError, match="single Sandswap template ref"):
        SandswapRuntimeConfig(gateway_url="http://gw", agent_id="agent-1", default_template=ref)


def test_sandswap_template_map_rejects_path_tokens() -> None:
    with pytest.raises(ValidationError, match=r"template_map\['python:3\.12'\]"):
        SandswapRuntimeConfig(
            gateway_url="http://gw",
            agent_id="agent-1",
            template_map={"python:3.12": "docker.io/library/python"},
        )


def test_rendered_config_skeleton_includes_sandswap_section(tmp_path) -> None:
    from opensandbox_server.cli import render_full_config

    path = render_full_config(str(tmp_path / "server.toml"), force=True)
    content = path.read_text()
    assert "[sandswap]" in content
    assert "template_map = {}" in content
    assert 'gateway_url = ""' in content


def test_execd_key_ring_round_trip(tmp_path) -> None:
    # The adapter derives the same tokens from the same file; pin the format.
    from opensandbox_server.services.execd_auth import ExecdTokenManager

    key_file = tmp_path / "keys.json"
    key_file.write_text(
        json.dumps({"active": "k1", "keys": {"k1": base64.b64encode(b"k" * 32).decode()}})
    )
    manager = ExecdTokenManager(ExecdConfig(auth_signing_key_file=str(key_file)))
    env_value = manager.mint_env_value(nonce="ssw-sandfs-8e4f2a91")
    assert env_value.startswith("sha256:k1:ssw-sandfs-8e4f2a91:")
    assert manager.resolve_raw_token(env_value)
