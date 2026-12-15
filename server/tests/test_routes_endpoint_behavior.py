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
from types import SimpleNamespace

import yaml
from fastapi.testclient import TestClient

from opensandbox_server.api import lifecycle
from opensandbox_server.api.schema import Endpoint
from opensandbox_server.services.constants import (
    EGRESS_ROUTING_CONTROL_PLANE,
    OPEN_SANDBOX_EGRESS_ROUTING_HEADER,
    OPEN_SANDBOX_INGRESS_HEADER,
    OPEN_SANDBOX_ORIGIN_HEADER,
    OPEN_SANDBOX_SECURE_ACCESS_HEADER,
)


def _load_lifecycle_spec() -> dict:
    spec_path = Path(__file__).resolve().parents[2] / "specs" / "sandbox-lifecycle.yml"
    return yaml.safe_load(spec_path.read_text())


def test_get_endpoint_openapi_preserves_public_description(client: TestClient) -> None:
    response = client.get("/openapi.json")
    assert response.status_code == 200
    paths = response.json()["paths"]
    spec = _load_lifecycle_spec()
    expected = " ".join(
        spec["paths"]["/sandboxes/{sandboxId}/endpoints/{port}"]["get"]["description"].split()
    )

    for prefix in ("", "/v1"):
        operation = paths[f"{prefix}/sandboxes/{{sandbox_id}}/endpoints/{{port}}"]["get"]
        description = " ".join(operation["description"].split())
        assert description.startswith(expected)
        assert "secure_access signing keys" in description
        assert "Invalid or unsupported signed-route expirations are rejected" in description
        assert "rather than returning an unsigned route" in description


def test_lifecycle_spec_page_size_bounds_match_the_server(client: TestClient) -> None:
    server_paths = client.get("/openapi.json").json()["paths"]
    spec = _load_lifecycle_spec()

    for path in ("/sandboxes", "/snapshots", "/templates"):
        spec_schema = next(
            param["schema"]
            for param in spec["paths"][path]["get"]["parameters"]
            if param.get("name") == "pageSize"
        )
        server_schema = next(
            param["schema"]
            for param in server_paths[f"/v1{path}"]["get"]["parameters"]
            if param["name"] == "pageSize"
        )
        assert (spec_schema.get("minimum"), spec_schema.get("maximum")) == (
            server_schema.get("minimum"),
            server_schema.get("maximum"),
        ), path


def test_lifecycle_spec_names_the_origin_and_egress_routing_headers() -> None:
    spec = _load_lifecycle_spec()
    operation = spec["paths"]["/sandboxes/{sandboxId}/endpoints/{port}"]["get"]

    assert OPEN_SANDBOX_ORIGIN_HEADER in operation["responses"]["200"]["headers"]
    assert OPEN_SANDBOX_EGRESS_ROUTING_HEADER in operation["responses"]["200"]["headers"]


def test_get_endpoint_returns_service_result(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
) -> None:
    calls: list[tuple[str, int]] = []

    class StubService:
        @staticmethod
        def get_endpoint(sandbox_id: str, port: int, **kwargs) -> Endpoint:
            calls.append((sandbox_id, port))
            return Endpoint(endpoint="10.57.1.91:40109/proxy/44772")

    monkeypatch.setattr(lifecycle, "sandbox_service", StubService())

    response = client.get(
        "/v1/sandboxes/sbx-001/endpoints/44772",
        headers=auth_headers,
    )

    assert response.status_code == 200
    assert response.json()["endpoint"] == "10.57.1.91:40109/proxy/44772"
    assert calls == [("sbx-001", 44772)]


def test_get_endpoint_preserves_ingress_header(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
) -> None:
    class StubService:
        @staticmethod
        def get_endpoint(sandbox_id: str, port: int, **kwargs) -> Endpoint:
            return Endpoint(
                endpoint="gateway.example.com",
                headers={OPEN_SANDBOX_INGRESS_HEADER: "sbx-001-44772"},
            )

    monkeypatch.setattr(lifecycle, "sandbox_service", StubService())

    response = client.get(
        "/v1/sandboxes/sbx-001/endpoints/44772",
        headers=auth_headers,
    )

    assert response.status_code == 200
    assert response.json()["headers"] == {OPEN_SANDBOX_INGRESS_HEADER: "sbx-001-44772"}


def test_get_endpoint_use_server_proxy_rewrites_url(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
) -> None:
    class StubService:
        @staticmethod
        def get_endpoint(sandbox_id: str, port: int, **kwargs) -> Endpoint:
            return Endpoint(endpoint="10.57.1.91:40109/proxy/44772")

    monkeypatch.setattr(lifecycle, "sandbox_service", StubService())

    response = client.get(
        "/v1/sandboxes/sbx-001/endpoints/44772",
        params={"use_server_proxy": "true"},
        headers=auth_headers,
    )

    assert response.status_code == 200
    # The mount prefix the client came through (/v1) must be preserved: the
    # proxy routes live under the same prefix, and on shared hosts the bare
    # root path belongs to a different backend.
    assert response.json()["endpoint"] == "testserver/v1/sandboxes/sbx-001/proxy/44772"


def test_get_endpoint_use_server_proxy_omits_ingress_header(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
) -> None:
    class StubService:
        @staticmethod
        def get_endpoint(sandbox_id: str, port: int, **kwargs) -> Endpoint:
            return Endpoint(
                endpoint="gateway.example.com",
                headers={
                    OPEN_SANDBOX_INGRESS_HEADER.lower(): "sbx-001-44772",
                    OPEN_SANDBOX_SECURE_ACCESS_HEADER: "secure-token",
                },
            )

    monkeypatch.setattr(lifecycle, "sandbox_service", StubService())

    response = client.get(
        "/v1/sandboxes/sbx-001/endpoints/44772",
        params={"use_server_proxy": "true"},
        headers=auth_headers,
    )

    assert response.status_code == 200
    assert response.json()["headers"] == {OPEN_SANDBOX_SECURE_ACCESS_HEADER: "secure-token"}


def test_get_endpoint_use_server_proxy_without_mount_prefix(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
) -> None:
    class StubService:
        @staticmethod
        def get_endpoint(sandbox_id: str, port: int, **kwargs) -> Endpoint:
            return Endpoint(endpoint="10.57.1.91:40109/proxy/44772")

    monkeypatch.setattr(lifecycle, "sandbox_service", StubService())

    response = client.get(
        "/sandboxes/sbx-001/endpoints/44772",
        params={"use_server_proxy": "true"},
        headers=auth_headers,
    )

    assert response.status_code == 200
    assert response.json()["endpoint"] == "testserver/sandboxes/sbx-001/proxy/44772"


def test_get_endpoint_use_server_proxy_prefers_server_eip(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
) -> None:
    class StubService:
        @staticmethod
        def get_endpoint(sandbox_id: str, port: int, **kwargs) -> Endpoint:
            return Endpoint(endpoint="10.57.1.91:40109/proxy/44772")

    monkeypatch.setattr(lifecycle, "sandbox_service", StubService())
    monkeypatch.setattr(
        lifecycle,
        "get_config",
        lambda: SimpleNamespace(server=SimpleNamespace(eip="sandbox.example.com/opensandbox/")),
    )

    response = client.get(
        "/v1/sandboxes/sbx-001/endpoints/44772",
        params={"use_server_proxy": "true"},
        headers=auth_headers,
    )

    assert response.status_code == 200
    assert (
        response.json()["endpoint"]
        == "sandbox.example.com/opensandbox/sandboxes/sbx-001/proxy/44772"
    )


def test_get_endpoint_rejects_server_proxy_with_expires(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
) -> None:
    class StubService:
        @staticmethod
        def get_endpoint(sandbox_id: str, port: int, **kwargs) -> Endpoint:
            raise AssertionError("signed endpoint resolution should not run")

    monkeypatch.setattr(lifecycle, "sandbox_service", StubService())

    response = client.get(
        "/v1/sandboxes/sbx-001/endpoints/44772",
        params={"use_server_proxy": "true", "expires": "2000000000"},
        headers=auth_headers,
    )

    assert response.status_code == 400
    payload = response.json()
    assert payload["code"] == "SANDBOX::INVALID_PARAMETER"
    assert "use_server_proxy cannot be combined with expires" in payload["message"]


def test_get_endpoint_rejects_non_numeric_port(
    client: TestClient,
    auth_headers: dict,
) -> None:
    response = client.get(
        "/v1/sandboxes/sbx-001/endpoints/not-a-port",
        headers=auth_headers,
    )

    assert response.status_code == 400


def test_get_endpoint_passes_expires_to_service(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
) -> None:
    captured: dict = {}

    class StubService:
        @staticmethod
        def get_endpoint(sandbox_id: str, port: int, **kwargs) -> Endpoint:
            captured.update({"sandbox_id": sandbox_id, "port": port, **kwargs})
            return Endpoint(endpoint="sandbox.example.com")

    monkeypatch.setattr(lifecycle, "sandbox_service", StubService())

    response = client.get(
        "/v1/sandboxes/sbx-001/endpoints/44772",
        params={"expires": "2000000000"},
        headers=auth_headers,
    )

    assert response.status_code == 200
    assert captured.get("expires") == 2000000000


def test_get_endpoint_unsigned_when_expires_omitted(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
) -> None:
    captured: dict = {}

    class StubService:
        @staticmethod
        def get_endpoint(sandbox_id: str, port: int, **kwargs) -> Endpoint:
            captured.update(kwargs)
            return Endpoint(endpoint="sandbox.example.com")

    monkeypatch.setattr(lifecycle, "sandbox_service", StubService())

    response = client.get(
        "/v1/sandboxes/sbx-001/endpoints/44772",
        headers=auth_headers,
    )

    assert response.status_code == 200
    assert captured.get("expires") is None


def test_get_endpoint_reports_template_runtime_source_for_fsb_ids(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
) -> None:
    class StubService:
        @staticmethod
        def get_endpoint(sandbox_id: str, port: int, **kwargs) -> Endpoint:
            return Endpoint(endpoint=f"{sandbox_id}-endpoint")

    monkeypatch.setattr(lifecycle, "sandbox_service", StubService())

    fsb_response = client.get(
        "/v1/sandboxes/fsb-abc123/endpoints/44772",
        headers=auth_headers,
    )
    assert fsb_response.status_code == 200
    assert fsb_response.headers["OPEN-SANDBOX-ORIGIN"] == "template"
    assert fsb_response.headers[OPEN_SANDBOX_EGRESS_ROUTING_HEADER] == EGRESS_ROUTING_CONTROL_PLANE

    container_response = client.get(
        "/v1/sandboxes/sbx-001/endpoints/44772",
        headers=auth_headers,
    )
    assert container_response.status_code == 200
    assert "OPEN-SANDBOX-ORIGIN" not in container_response.headers
    assert OPEN_SANDBOX_EGRESS_ROUTING_HEADER not in container_response.headers


def test_get_endpoint_reports_control_plane_egress_without_forging_origin(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
) -> None:
    class StubService:
        @staticmethod
        def uses_control_plane_egress_routing(sandbox_id: str) -> bool:
            return sandbox_id == "sbx-kruise"

        @staticmethod
        def get_endpoint(sandbox_id: str, port: int, **kwargs) -> Endpoint:
            return Endpoint(endpoint=f"{sandbox_id}-endpoint")

    monkeypatch.setattr(lifecycle, "sandbox_service", StubService())

    response = client.get(
        "/v1/sandboxes/sbx-kruise/endpoints/44772",
        headers={**auth_headers, "Origin": "https://console.example.com"},
    )
    assert response.status_code == 200
    assert OPEN_SANDBOX_ORIGIN_HEADER not in response.headers
    assert response.headers[OPEN_SANDBOX_EGRESS_ROUTING_HEADER] == EGRESS_ROUTING_CONTROL_PLANE
    exposed = {
        item.strip().lower()
        for item in response.headers.get("access-control-expose-headers", "").split(",")
        if item.strip()
    }
    assert OPEN_SANDBOX_EGRESS_ROUTING_HEADER.lower() in exposed
