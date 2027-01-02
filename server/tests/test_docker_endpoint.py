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

from pathlib import Path
from unittest.mock import MagicMock, patch

import pytest
import yaml

from opensandbox_server.services.constants import (
    OPEN_SANDBOX_EGRESS_AUTH_HEADER,
    SANDBOX_EMBEDDING_PROXY_PORT_LABEL,
    SANDBOX_EGRESS_AUTH_TOKEN_METADATA_KEY,
    SANDBOX_HTTP_PORT_LABEL,
)
from opensandbox_server.services.docker import DockerSandboxService
from opensandbox_server.services.docker.metadata import DockerMetadataStore
from opensandbox_server.services.docker.networking import EGRESS_SIDECAR_LABEL
from opensandbox_server.config import AppConfig, RuntimeConfig, DockerConfig, ServerConfig


@pytest.fixture(autouse=True)
def _isolate_docker_metadata_store(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    monkeypatch.setattr(
        "opensandbox_server.services.docker.docker_service.DockerMetadataStore",
        lambda root=None: DockerMetadataStore(root=root or (tmp_path / "metadata")),
    )

@pytest.fixture
def mock_docker_service():
    config = AppConfig(
        server=ServerConfig(port=8080, host="0.0.0.0"),
        runtime=RuntimeConfig(type="docker", execd_image="test/execd:latest"),
        router=None,
        docker=DockerConfig(network_mode="bridge"),
    )

    with patch("docker.from_env") as mock_docker:
        mock_client = MagicMock()
        mock_docker.return_value = mock_client

        service = DockerSandboxService(config=config)
        service.docker_client = mock_client

        yield service, mock_client

def test_get_endpoint_host_mode(mock_docker_service):
    service, mock_client = mock_docker_service
    service.app_config.docker.network_mode = "host"
    service.network_mode = "host"

    mock_container = MagicMock()
    mock_container.attrs = {"State": {"Running": True}}
    mock_client.containers.list.return_value = [mock_container]

    with patch("opensandbox_server.services.sandbox_service.SandboxService._resolve_bind_ip", return_value="10.0.0.1"):
        endpoint = service.get_endpoint("sbx-123", 8080, resolve_internal=False)
        assert endpoint.endpoint == "10.0.0.1:8080"

    endpoint_internal = service.get_endpoint("sbx-123", 8080, resolve_internal=True)
    assert endpoint_internal.endpoint == "127.0.0.1:8080"


def test_get_endpoint_bridge_http_port(mock_docker_service):
    service, mock_client = mock_docker_service
    service.app_config.docker.network_mode = "bridge"
    service.network_mode = "bridge"

    labels = {
        "opensandbox.io/embedding-proxy-port": "50002",
        "opensandbox.io/http-port": "50001",
    }
    mock_container = MagicMock()
    mock_container.attrs = {
        "State": {"Running": True},
        "Config": {"Labels": labels},
        "NetworkSettings": {"IPAddress": "172.17.0.5"},
    }
    mock_client.containers.list.return_value = [mock_container]

    with patch("opensandbox_server.services.sandbox_service.SandboxService._resolve_bind_ip", return_value="192.168.1.100"):
        endpoint = service.get_endpoint("sbx-123", 8080, resolve_internal=False)

    assert endpoint.endpoint == "192.168.1.100:50001"


def test_get_endpoint_bridge_other_port_via_execd(mock_docker_service):
    service, mock_client = mock_docker_service
    service.app_config.docker.network_mode = "bridge"
    service.network_mode = "bridge"

    labels = {
        "opensandbox.io/embedding-proxy-port": "50002",
        "opensandbox.io/http-port": "50001",
    }
    mock_container = MagicMock()
    mock_container.attrs = {
        "State": {"Running": True},
        "Config": {"Labels": labels},
        "NetworkSettings": {"IPAddress": "172.17.0.5"},
    }
    mock_client.containers.list.return_value = [mock_container]

    with patch("opensandbox_server.services.sandbox_service.SandboxService._resolve_bind_ip", return_value="192.168.1.100"):
        endpoint = service.get_endpoint("sbx-123", 6000, resolve_internal=False)

    assert endpoint.endpoint == "192.168.1.100:50002/proxy/6000"


def test_get_endpoint_bridge_egress_port_includes_auth_header(mock_docker_service):
    service, mock_client = mock_docker_service
    service.app_config.docker.network_mode = "bridge"
    service.network_mode = "bridge"

    labels = {
        "opensandbox.io/embedding-proxy-port": "50002",
        "opensandbox.io/http-port": "50001",
        "opensandbox.io/egress-auth-token": "egress-token",
    }
    mock_container = MagicMock()
    mock_container.attrs = {
        "State": {"Running": True},
        "Config": {"Labels": labels},
        "NetworkSettings": {"IPAddress": "172.17.0.5"},
    }
    mock_client.containers.list.return_value = [mock_container]

    with patch("opensandbox_server.services.sandbox_service.SandboxService._resolve_bind_ip", return_value="192.168.1.100"):
        endpoint = service.get_endpoint("sbx-123", 18080, resolve_internal=False)

    assert endpoint.endpoint == "192.168.1.100:50002/proxy/18080"
    assert endpoint.headers == {OPEN_SANDBOX_EGRESS_AUTH_HEADER: "egress-token"}


def test_get_endpoint_bridge_non_egress_port_does_not_include_auth_header(
    mock_docker_service,
):
    service, mock_client = mock_docker_service
    service.app_config.docker.network_mode = "bridge"
    service.network_mode = "bridge"

    labels = {
        SANDBOX_EMBEDDING_PROXY_PORT_LABEL: "50002",
        SANDBOX_EGRESS_AUTH_TOKEN_METADATA_KEY: "egress-token",
    }
    mock_container = MagicMock()
    mock_container.attrs = {
        "State": {"Running": True},
        "Config": {"Labels": labels},
        "NetworkSettings": {"IPAddress": "172.17.0.5"},
    }
    mock_client.containers.list.return_value = [mock_container]

    with patch("opensandbox_server.services.sandbox_service.SandboxService._resolve_bind_ip", return_value="192.168.1.100"):
        endpoint = service.get_endpoint("sbx-123", 44772, resolve_internal=False)

    assert endpoint.endpoint == "192.168.1.100:50002/proxy/44772"
    assert endpoint.headers is None

def test_get_endpoint_bridge_internal_resolution(mock_docker_service):
    service, mock_client = mock_docker_service
    service.app_config.docker.network_mode = "bridge"
    service.network_mode = "bridge"

    mock_container = MagicMock()
    mock_container.attrs = {
        "State": {"Running": True},
        "NetworkSettings": {"IPAddress": "10.0.0.5"},
    }
    mock_client.containers.list.return_value = [mock_container]

    endpoint = service.get_endpoint("sbx-123", 8080, resolve_internal=True)
    assert endpoint.endpoint == "10.0.0.5:8080"



@pytest.mark.parametrize(
    ("network_mode", "network_settings", "expected"),
    [
        pytest.param(
            "bridge",
            {"IPAddress": "", "GlobalIPv6Address": "2001:db8::10"},
            "[2001:db8::10]:8080",
            id="bridge-top-level-ipv6-only",
        ),
        pytest.param(
            "bridge",
            {
                "IPAddress": "",
                "GlobalIPv6Address": "",
                "Networks": {"bridge": {"IPAddress": "", "GlobalIPv6Address": "2001:db8::11"}},
            },
            "[2001:db8::11]:8080",
            id="bridge-per-network-ipv6-only",
        ),
        pytest.param(
            "my-app-net",
            {
                "IPAddress": "172.17.0.3",
                "Networks": {
                    "bridge": {"IPAddress": "172.17.0.3"},
                    "my-app-net": {"IPAddress": "", "GlobalIPv6Address": "2001:db8::12"},
                },
            },
            "[2001:db8::12]:8080",
            id="configured-network-preferred",
        ),
        pytest.param(
            "my-app-net",
            {
                "IPAddress": "",
                "Networks": {
                    "my-app-net": {"IPAddress": "", "GlobalIPv6Address": ""},
                    "bridge": {"IPAddress": "", "GlobalIPv6Address": "2001:db8::13"},
                },
            },
            "[2001:db8::13]:8080",
            id="fallback-per-network-ipv6",
        ),
        pytest.param(
            "bridge",
            {"IPAddress": "10.0.0.5", "GlobalIPv6Address": "2001:db8::14"},
            "10.0.0.5:8080",
            id="dual-stack-top-level-prefers-ipv4",
        ),
        pytest.param(
            "my-app-net",
            {
                "IPAddress": "",
                "Networks": {
                    "bridge": {"IPAddress": "", "GlobalIPv6Address": "2001:db8::15"},
                    "my-app-net": {"IPAddress": "192.168.100.5", "GlobalIPv6Address": "2001:db8::16"},
                },
            },
            "192.168.100.5:8080",
            id="dual-stack-configured-prefers-ipv4",
        ),
    ],
)
def test_get_endpoint_bridge_internal_ipv6_resolution(
    mock_docker_service, network_mode, network_settings, expected
):
    service, mock_client = mock_docker_service
    service.app_config.docker.network_mode = network_mode
    service.network_mode = network_mode
    mock_container = MagicMock()
    mock_container.attrs = {
        "State": {"Running": True},
        "NetworkSettings": network_settings,
    }
    mock_client.containers.list.return_value = [mock_container]

    endpoint = service.get_endpoint("sbx-123", 8080, resolve_internal=True)

    assert endpoint.endpoint == expected



def test_get_endpoint_unconfigured_bridge_fallback_preserves_available_ipv4(mock_docker_service):
    service, mock_client = mock_docker_service
    mock_container = MagicMock()
    mock_container.attrs = {
        "State": {"Running": True},
        "NetworkSettings": {
            "IPAddress": "",
            "GlobalIPv6Address": "",
            "Networks": {
                "net-v6": {"IPAddress": "", "GlobalIPv6Address": "2001:db8::20"},
                "net-v4": {"IPAddress": "192.168.100.20", "GlobalIPv6Address": ""},
            },
        },
    }
    mock_client.containers.list.return_value = [mock_container]

    endpoint = service.get_endpoint("sbx-123", 8080, resolve_internal=True)

    assert endpoint.endpoint == "192.168.100.20:8080"


def test_get_endpoint_bridge_internal_still_requires_an_assigned_address(mock_docker_service):
    from fastapi import HTTPException

    service, mock_client = mock_docker_service
    mock_container = MagicMock()
    mock_container.attrs = {
        "State": {"Running": True},
        "NetworkSettings": {
            "IPAddress": "",
            "GlobalIPv6Address": "",
            "Networks": {"bridge": None},
        },
    }
    mock_client.containers.list.return_value = [mock_container]

    with pytest.raises(HTTPException) as exc_info:
        service.get_endpoint("sbx-123", 8080, resolve_internal=True)

    assert exc_info.value.status_code == 500
    assert exc_info.value.detail["message"] == "Container is running but has no assigned IP address."


def test_get_endpoint_user_mode_network_falls_back_to_host_mapped_endpoint(
    mock_docker_service,
):
    """`pasta` / `slirp4netns` sandboxes have no host-routable container IP.

    Podman reports an empty `IPAddress` and no `Networks` entry for them, so internal
    resolution has to use the published host ports instead of raising
    NETWORK_MODE_ENDPOINT_UNAVAILABLE.
    """
    service, mock_client = mock_docker_service
    service.app_config.docker.network_mode = "pasta"
    service.network_mode = "pasta"

    labels = {SANDBOX_EMBEDDING_PROXY_PORT_LABEL: "50002"}
    mock_container = MagicMock()
    mock_container.attrs = {
        "State": {"Running": True},
        "Config": {"Labels": labels},
        "NetworkSettings": {"IPAddress": "", "Networks": {}},
    }
    mock_client.containers.list.return_value = [mock_container]

    endpoint = service.get_endpoint("sbx-123", 5900, resolve_internal=True)

    assert endpoint.endpoint == "127.0.0.1:50002/proxy/5900"


def test_get_endpoint_bridge_internal_resolution_with_egress_sidecar_falls_back_to_host_mapped_endpoint(
    mock_docker_service,
):
    service, mock_client = mock_docker_service
    service.app_config.docker.network_mode = "bridge"
    service.network_mode = "bridge"

    labels = {
        SANDBOX_EMBEDDING_PROXY_PORT_LABEL: "50002",
        SANDBOX_EGRESS_AUTH_TOKEN_METADATA_KEY: "egress-token",
    }
    mock_container = MagicMock()
    mock_container.attrs = {
        "State": {"Running": True},
        "Config": {"Labels": labels},
        "NetworkSettings": {"IPAddress": ""},
    }
    mock_client.containers.list.return_value = [mock_container]

    endpoint = service.get_endpoint("sbx-123", 18080, resolve_internal=True)

    assert endpoint.endpoint == "127.0.0.1:50002/proxy/18080"
    assert endpoint.headers == {OPEN_SANDBOX_EGRESS_AUTH_HEADER: "egress-token"}


def test_get_endpoint_bridge_internal_resolution_with_egress_sidecar_ignores_container_ip(
    mock_docker_service,
):
    service, mock_client = mock_docker_service
    service.app_config.docker.network_mode = "bridge"
    service.network_mode = "bridge"

    labels = {
        SANDBOX_EMBEDDING_PROXY_PORT_LABEL: "50002",
        SANDBOX_EGRESS_AUTH_TOKEN_METADATA_KEY: "egress-token",
    }
    mock_container = MagicMock()
    mock_container.attrs = {
        "State": {"Running": True},
        "Config": {"Labels": labels},
        "NetworkSettings": {"IPAddress": "10.0.0.5"},
    }
    mock_client.containers.list.return_value = [mock_container]

    endpoint = service.get_endpoint("sbx-123", 18080, resolve_internal=True)

    assert endpoint.endpoint == "127.0.0.1:50002/proxy/18080"
    assert endpoint.headers == {OPEN_SANDBOX_EGRESS_AUTH_HEADER: "egress-token"}


def test_get_endpoint_bridge_internal_resolution_with_egress_sidecar_uses_proxy_host_not_eip(
    mock_docker_service,
):
    service, mock_client = mock_docker_service
    service.app_config.server.host = "0.0.0.0"
    service.app_config.server.eip = "203.0.113.10"
    service.app_config.docker.network_mode = "bridge"
    service.network_mode = "bridge"

    labels = {
        SANDBOX_EMBEDDING_PROXY_PORT_LABEL: "50002",
        SANDBOX_EGRESS_AUTH_TOKEN_METADATA_KEY: "egress-token",
    }
    mock_container = MagicMock()
    mock_container.attrs = {
        "State": {"Running": True},
        "Config": {"Labels": labels},
        "NetworkSettings": {"IPAddress": ""},
    }
    mock_client.containers.list.return_value = [mock_container]

    endpoint = service.get_endpoint("sbx-123", 18080, resolve_internal=True)

    assert endpoint.endpoint == "127.0.0.1:50002/proxy/18080"
    assert endpoint.headers == {OPEN_SANDBOX_EGRESS_AUTH_HEADER: "egress-token"}


def test_get_endpoint_bridge_public_uses_eip_when_set(mock_docker_service):
    """Client-facing host-mapped endpoint (use_proxy_host default) keeps the public EIP."""
    service, mock_client = mock_docker_service
    service.app_config.server.host = "0.0.0.0"
    service.app_config.server.eip = "203.0.113.10"
    service.app_config.docker.network_mode = "bridge"
    service.network_mode = "bridge"

    labels = {
        SANDBOX_EMBEDDING_PROXY_PORT_LABEL: "50002",
        SANDBOX_HTTP_PORT_LABEL: "51000",
    }
    mock_container = MagicMock()
    mock_container.attrs = {
        "State": {"Running": True},
        "Config": {"Labels": labels},
        "NetworkSettings": {"IPAddress": "10.0.0.5"},
    }
    mock_client.containers.list.return_value = [mock_container]

    endpoint = service.get_endpoint("sbx-123", 8080, resolve_internal=False)

    assert endpoint.endpoint == "203.0.113.10:51000"


def test_get_endpoint_bridge_proxy_uses_local_host_not_eip_when_use_proxy_host(
    mock_docker_service,
):
    """Server-side proxy target (use_proxy_host=True) uses the local proxy host, not the EIP.

    Regression for the resolve_internal=false + server.eip scenario: proxied
    requests must be routed to a locally reachable host even when the deployment
    advertises a public EIP.
    """
    service, mock_client = mock_docker_service
    service.app_config.server.host = "0.0.0.0"
    service.app_config.server.eip = "203.0.113.10"
    service.app_config.docker.network_mode = "bridge"
    service.network_mode = "bridge"

    labels = {
        SANDBOX_EMBEDDING_PROXY_PORT_LABEL: "50002",
        SANDBOX_HTTP_PORT_LABEL: "51000",
    }
    mock_container = MagicMock()
    mock_container.attrs = {
        "State": {"Running": True},
        "Config": {"Labels": labels},
        "NetworkSettings": {"IPAddress": "10.0.0.5"},
    }
    mock_client.containers.list.return_value = [mock_container]

    endpoint = service.get_endpoint(
        "sbx-123", 8080, resolve_internal=False, use_proxy_host=True
    )

    assert endpoint.endpoint == "127.0.0.1:51000"
    assert endpoint.headers is None


def _bridge_container(mock_client, labels):
    mock_container = MagicMock()
    mock_container.attrs = {
        "State": {"Running": True},
        "Config": {"Labels": labels},
        "NetworkSettings": {"IPAddress": "172.17.0.5"},
    }
    mock_client.containers.list.return_value = [mock_container]


@pytest.mark.parametrize("server_host", ["0.0.0.0", "192.168.1.10"])
def test_proxy_host_dials_the_publish_host(mock_docker_service, server_host):
    """Host-mapped ports answer only on [docker].publish_host, whatever the server binds to."""
    service, mock_client = mock_docker_service
    service.app_config.server.host = server_host
    service.app_config.docker.publish_host = "172.17.0.1"
    _bridge_container(
        mock_client,
        {
            SANDBOX_EMBEDDING_PROXY_PORT_LABEL: "50002",
            SANDBOX_HTTP_PORT_LABEL: "51000",
            SANDBOX_EGRESS_AUTH_TOKEN_METADATA_KEY: "egress-token",
        },
    )

    with patch(
        "opensandbox_server.services.docker.networking._running_inside_docker_container",
        return_value=False,
    ):
        proxied = service.get_endpoint("sbx-123", 8080, use_proxy_host=True)
        sidecar = service.get_endpoint("sbx-123", 8080, resolve_internal=True)
        assert service._resolve_proxy_host() == "172.17.0.1"

    assert proxied.endpoint == "172.17.0.1:51000"
    assert sidecar.endpoint == "172.17.0.1:51000"


def test_proxy_host_keeps_docker_host_ip_over_publish_host_in_container(mock_docker_service):
    service, mock_client = mock_docker_service
    service.app_config.docker.publish_host = "172.17.0.1"
    service.app_config.docker.host_ip = "host.docker.internal"
    _bridge_container(mock_client, {SANDBOX_HTTP_PORT_LABEL: "51000"})

    with patch(
        "opensandbox_server.services.docker.networking._running_inside_docker_container",
        return_value=True,
    ):
        endpoint = service.get_endpoint("sbx-123", 8080, use_proxy_host=True)

    assert endpoint.endpoint == "host.docker.internal:51000"


def test_host_mode_proxy_host_ignores_publish_host(mock_docker_service):
    """Host networking publishes no ports, so publish_host says nothing about where they answer."""
    service, mock_client = mock_docker_service
    service.app_config.docker.network_mode = "host"
    service.network_mode = "host"
    service.app_config.docker.publish_host = "172.17.0.1"
    mock_container = MagicMock()
    mock_container.attrs = {"State": {"Running": True}}
    mock_client.containers.list.return_value = [mock_container]

    with patch(
        "opensandbox_server.services.docker.networking._running_inside_docker_container",
        return_value=False,
    ):
        endpoint = service.get_endpoint("sbx-123", 8080, use_proxy_host=True)

    assert endpoint.endpoint == "127.0.0.1:8080"


def test_get_endpoint_bridge_uses_docker_host_ip_when_server_in_container():
    config = AppConfig(
        server=ServerConfig(port=8080, host="0.0.0.0"),
        runtime=RuntimeConfig(type="docker", execd_image="test/execd:latest"),
        router=None,
        docker=DockerConfig(network_mode="bridge", host_ip="10.57.1.91"),
    )
    with patch("docker.from_env") as mock_docker:
        mock_client = MagicMock()
        mock_docker.return_value = mock_client
        service = DockerSandboxService(config=config)
        service.docker_client = mock_client

    labels = {
        "opensandbox.io/embedding-proxy-port": "40109",
        "opensandbox.io/http-port": "50001",
    }
    mock_container = MagicMock()
    mock_container.attrs = {
        "State": {"Running": True},
        "Config": {"Labels": labels},
        "NetworkSettings": {"IPAddress": "172.17.0.5"},
    }
    mock_client.containers.list.return_value = [mock_container]

    with patch("opensandbox_server.services.docker.networking._running_inside_docker_container", return_value=True):
        endpoint = service.get_endpoint("sbx-123", 44772, resolve_internal=False)

    assert endpoint.endpoint == "10.57.1.91:40109/proxy/44772"


def test_get_endpoint_user_defined_network_external(mock_docker_service):
    """External endpoint for a user-defined network uses host port bindings, same as bridge."""
    service, mock_client = mock_docker_service
    service.app_config.docker.network_mode = "my-app-net"
    service.network_mode = "my-app-net"

    labels = {
        "opensandbox.io/embedding-proxy-port": "51000",
        "opensandbox.io/http-port": "51001",
    }
    mock_container = MagicMock()
    mock_container.attrs = {
        "State": {"Running": True},
        "Config": {"Labels": labels},
        "NetworkSettings": {
            "IPAddress": "",
            "Networks": {"my-app-net": {"IPAddress": "192.168.100.5"}},
        },
    }
    mock_client.containers.list.return_value = [mock_container]

    with patch("opensandbox_server.services.sandbox_service.SandboxService._resolve_bind_ip", return_value="10.0.1.1"):
        ep_http = service.get_endpoint("sbx-123", 8080, resolve_internal=False)
        ep_proxy = service.get_endpoint("sbx-123", 5000, resolve_internal=False)

    assert ep_http.endpoint == "10.0.1.1:51001"
    assert ep_proxy.endpoint == "10.0.1.1:51000/proxy/5000"


def test_get_endpoint_user_defined_network_internal_prefers_configured_network(mock_docker_service):
    """resolve_internal=True on a user-defined network returns the IP from that specific network."""
    service, mock_client = mock_docker_service
    service.app_config.docker.network_mode = "my-app-net"
    service.network_mode = "my-app-net"

    mock_container = MagicMock()
    mock_container.attrs = {
        "State": {"Running": True},
        "NetworkSettings": {
            # top-level IPAddress is empty for user-defined networks
            "IPAddress": "",
            "Networks": {
                "bridge": {"IPAddress": "172.17.0.3"},
                "my-app-net": {"IPAddress": "192.168.100.5"},
            },
        },
    }
    mock_client.containers.list.return_value = [mock_container]

    endpoint = service.get_endpoint("sbx-123", 8080, resolve_internal=True)

    assert endpoint.endpoint == "192.168.100.5:8080"


def test_extract_bridge_ip_falls_back_when_named_network_ip_missing(mock_docker_service):
    """_extract_bridge_ip falls back to any available network IP when the named entry is empty."""
    service, _ = mock_docker_service
    service.network_mode = "my-app-net"

    mock_container = MagicMock()
    mock_container.attrs = {
        "NetworkSettings": {
            "IPAddress": "",
            "Networks": {
                "my-app-net": {"IPAddress": ""},   # empty — simulate container still attaching
                "bridge": {"IPAddress": "172.17.0.9"},
            },
        },
    }

    ip = service._extract_bridge_ip(mock_container)
    assert ip == "172.17.0.9"


_EGRESS_LABELS = {
    SANDBOX_EMBEDDING_PROXY_PORT_LABEL: "50002",
    SANDBOX_EGRESS_AUTH_TOKEN_METADATA_KEY: "egress-token",
}

_PROXY_LOOKUPS = [
    ("bridge", {"resolve_internal": False, "use_proxy_host": True}),
    ("bridge", {"resolve_internal": True}),
    ("host", {"resolve_internal": False, "use_proxy_host": True}),
    ("host", {"resolve_internal": True}),
]


def _container(*, paused, labels=None, running=True):
    container = MagicMock()
    container.attrs = {
        "State": {"Running": running, "Paused": paused},
        "Config": {"Labels": labels or {}},
        "NetworkSettings": {"IPAddress": "172.17.0.5"},
    }
    return container


def _serve_containers(mock_client, sandbox, sidecar=None):
    """Answer the sandbox and egress sidecar lookups by their label filter."""
    sidecar_filter = f"{EGRESS_SIDECAR_LABEL}=sbx-123"

    def list_containers(*args, filters=None, **kwargs):
        if (filters or {}).get("label") == sidecar_filter:
            if isinstance(sidecar, Exception):
                raise sidecar
            return [sidecar] if sidecar is not None else []
        return [sandbox]

    mock_client.containers.list.side_effect = list_containers


def _use_network_mode(service, network_mode):
    service.app_config.docker.network_mode = network_mode
    service.network_mode = network_mode


@pytest.mark.parametrize(("network_mode", "kwargs"), _PROXY_LOOKUPS)
def test_get_endpoint_for_the_proxy_rejects_a_paused_sandbox(mock_docker_service, network_mode, kwargs):
    # A paused container accepts the connection and never answers, so the
    # proxy must not be handed it as a target.
    from fastapi import HTTPException

    service, mock_client = mock_docker_service
    _use_network_mode(service, network_mode)
    _serve_containers(
        mock_client,
        _container(paused=True, labels=_EGRESS_LABELS),
        sidecar=_container(paused=True),
    )

    for port in (44772, 18080):
        with pytest.raises(HTTPException) as exc_info:
            service.get_endpoint("sbx-123", port, **kwargs)

        assert exc_info.value.status_code == 409
        assert exc_info.value.detail["code"] == "DOCKER::SANDBOX_NOT_RUNNING"


@pytest.mark.parametrize(("network_mode", "kwargs"), _PROXY_LOOKUPS)
def test_get_endpoint_for_the_proxy_rejects_an_exited_sandbox(mock_docker_service, network_mode, kwargs):
    # An exited container has no IP and refuses connections: answer the
    # state conflict instead of a 500 that calls the container running.
    from fastapi import HTTPException

    service, mock_client = mock_docker_service
    _use_network_mode(service, network_mode)
    exited = _container(paused=False, running=False, labels={SANDBOX_HTTP_PORT_LABEL: "50001"})
    exited.attrs["NetworkSettings"] = {"IPAddress": "", "Networks": {}}
    _serve_containers(mock_client, exited)

    with pytest.raises(HTTPException) as exc_info:
        service.get_endpoint("sbx-123", 44772, **kwargs)

    assert exc_info.value.status_code == 409
    assert exc_info.value.detail["code"] == "DOCKER::SANDBOX_NOT_RUNNING"


@pytest.mark.parametrize(("network_mode", "kwargs"), _PROXY_LOOKUPS)
def test_get_endpoint_for_the_proxy_judges_the_egress_api_by_the_sidecar(
    mock_docker_service, network_mode, kwargs
):
    # docker commit freezes only the sandbox container while a snapshot is
    # written: /proxy/{port} is refused, the sidecar's egress API is not.
    from fastapi import HTTPException

    service, mock_client = mock_docker_service
    _use_network_mode(service, network_mode)
    _serve_containers(
        mock_client,
        _container(paused=True, labels=_EGRESS_LABELS),
        sidecar=_container(paused=False),
    )

    with pytest.raises(HTTPException) as exc_info:
        service.get_endpoint("sbx-123", 44772, **kwargs)
    assert exc_info.value.status_code == 409

    endpoint = service.get_endpoint("sbx-123", 18080, **kwargs)

    direct = network_mode == "host" and not kwargs.get("resolve_internal")
    expected = "127.0.0.1:18080" if direct else "127.0.0.1:50002/proxy/18080"
    assert endpoint.endpoint == expected
    assert endpoint.headers == {OPEN_SANDBOX_EGRESS_AUTH_HEADER: "egress-token"}


@pytest.mark.parametrize(("network_mode", "kwargs"), _PROXY_LOOKUPS)
def test_get_endpoint_for_the_proxy_rejects_the_egress_api_of_an_exited_sandbox(
    mock_docker_service, network_mode, kwargs
):
    # The sidecar outlives an exited sandbox container, but the egress API is
    # reached through execd's /proxy route inside that container.
    from fastapi import HTTPException

    service, mock_client = mock_docker_service
    _use_network_mode(service, network_mode)
    _serve_containers(
        mock_client,
        _container(paused=False, running=False, labels=_EGRESS_LABELS),
        sidecar=_container(paused=False),
    )

    with pytest.raises(HTTPException) as exc_info:
        service.get_endpoint("sbx-123", 18080, **kwargs)

    assert exc_info.value.status_code == 409
    assert exc_info.value.detail["code"] == "DOCKER::SANDBOX_NOT_RUNNING"


@pytest.mark.parametrize(("network_mode", "kwargs"), _PROXY_LOOKUPS)
def test_get_endpoint_for_the_proxy_rejects_the_egress_api_of_a_paused_sidecar(
    mock_docker_service, network_mode, kwargs
):
    from fastapi import HTTPException

    service, mock_client = mock_docker_service
    _use_network_mode(service, network_mode)
    _serve_containers(
        mock_client,
        _container(paused=False, labels=_EGRESS_LABELS),
        sidecar=_container(paused=True),
    )

    with pytest.raises(HTTPException) as exc_info:
        service.get_endpoint("sbx-123", 18080, **kwargs)

    assert exc_info.value.status_code == 409
    assert exc_info.value.detail["code"] == "DOCKER::SANDBOX_NOT_RUNNING"


def test_get_endpoint_for_the_proxy_keeps_forwarding_when_the_sidecar_lookup_fails(
    mock_docker_service,
):
    from docker.errors import DockerException

    service, mock_client = mock_docker_service
    _use_network_mode(service, "bridge")
    _serve_containers(
        mock_client,
        _container(paused=False, labels=_EGRESS_LABELS),
        sidecar=DockerException("daemon busy"),
    )

    endpoint = service.get_endpoint("sbx-123", 18080, resolve_internal=True)

    assert endpoint.endpoint == "127.0.0.1:50002/proxy/18080"


def test_get_endpoint_public_lookup_still_answers_for_a_paused_sandbox(mock_docker_service):
    service, mock_client = mock_docker_service
    _use_network_mode(service, "bridge")
    _serve_containers(
        mock_client,
        _container(paused=True, labels=_EGRESS_LABELS),
        sidecar=_container(paused=True),
    )

    with patch("opensandbox_server.services.sandbox_service.SandboxService._resolve_bind_ip", return_value="192.168.1.100"):
        endpoint = service.get_endpoint("sbx-123", 44772, resolve_internal=False)
        egress_endpoint = service.get_endpoint("sbx-123", 18080, resolve_internal=False)

    assert endpoint.endpoint == "192.168.1.100:50002/proxy/44772"
    assert egress_endpoint.endpoint == "192.168.1.100:50002/proxy/18080"


def test_spec_declares_409_on_every_egress_api_operation():
    """/networkpolicy and /credential-vault proxy to port 18080, which a paused Docker sandbox answers with 409."""
    spec_path = Path(__file__).resolve().parents[2] / "specs" / "sandbox-lifecycle.yml"
    paths = yaml.safe_load(spec_path.read_text())["paths"]
    operations = {
        f"{method.upper()} {path}": operation
        for path, item in paths.items()
        if path.startswith(("/sandboxes/{sandboxId}/networkpolicy", "/sandboxes/{sandboxId}/credential-vault"))
        for method, operation in item.items()
        if method in {"get", "put", "post", "patch", "delete"}
    }

    assert len(operations) == 11
    assert [name for name, operation in operations.items() if "409" not in operation["responses"]] == []
