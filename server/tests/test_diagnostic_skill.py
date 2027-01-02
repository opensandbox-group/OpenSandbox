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

import shlex
from pathlib import Path
from unittest.mock import Mock
from urllib.parse import parse_qs, urlsplit

import pytest
import yaml
from fastapi.testclient import TestClient

from opensandbox_server.api import diagnostics
from opensandbox_server.services.diagnostics import DiagnosticContext
from opensandbox_server.services.docker.docker_diagnostics import DockerDiagnosticsMixin
from opensandbox_server.services.k8s.k8s_diagnostics import K8sDiagnosticsMixin

REPO_ROOT = Path(__file__).resolve().parents[2]
SKILL_PATH = REPO_ROOT / "skills" / "troubleshoot-sandbox" / "SKILL.md"
SPEC_PATH = REPO_ROOT / "specs" / "diagnostic-api.yml"


def _extract_diagnostics_urls() -> list[str]:
    urls: list[str] = []
    for line in SKILL_PATH.read_text(encoding="utf-8").splitlines():
        if not line.lstrip().startswith("curl "):
            continue
        for token in shlex.split(line):
            if token.startswith(("http://", "https://")) and "/diagnostics/" in token:
                urls.append(token)
    return urls


def test_troubleshoot_skill_http_examples_match_openapi_spec() -> None:
    spec = yaml.safe_load(SPEC_PATH.read_text(encoding="utf-8"))
    parameters = spec["components"]["parameters"]
    urls = _extract_diagnostics_urls()
    seen_paths: set[str] = set()

    for raw_url in urls:
        parsed = urlsplit(raw_url)
        path = parsed.path.removeprefix("/v1").replace("<sandbox-id>", "{sandboxId}")
        seen_paths.add(path)
        route = spec["paths"].get(path)
        assert route is not None, f"unknown diagnostics route in SKILL.md: {raw_url}"

        query = parse_qs(parsed.query, keep_blank_values=True)
        allowed: set[str] = set()
        for item in route["get"].get("parameters", []):
            param = parameters[item["$ref"].rsplit("/", 1)[-1]] if "$ref" in item else item
            if param["in"] != "query":
                continue
            allowed.add(param["name"])
            if param.get("required"):
                assert param["name"] in query, (
                    f"missing required query parameter {param['name']!r} in {raw_url}"
                )
        # FastAPI silently ignores unknown parameters such as the old tail and since.
        assert query.keys() <= allowed, f"unknown query parameters in {raw_url}"
        if "scope" in query:
            assert len(query["scope"]) == 1, f"repeated scope in {raw_url}"

    assert seen_paths == {path for path in spec["paths"] if "/diagnostics/" in path}

    properties = spec["components"]["schemas"]["DiagnosticContentResponse"]["properties"]
    reference = SKILL_PATH.read_text(encoding="utf-8").partition("## API Reference")[2]
    for field in ("delivery", "content", "contentUrl", "truncated", "warnings"):
        assert field in properties
        assert f"`{field}`" in reference


@pytest.mark.parametrize(
    ("service_type", "backend"),
    [(DockerDiagnosticsMixin, "docker"), (K8sDiagnosticsMixin, "kubernetes")],
)
def test_troubleshoot_skill_http_examples_succeed_against_app(
    client: TestClient,
    auth_headers: dict,
    monkeypatch,
    service_type: type[DockerDiagnosticsMixin | K8sDiagnosticsMixin],
    backend: str,
) -> None:
    # Keep each backend's scope validation and stub only the runtime lookups.
    service = service_type()
    context = DiagnosticContext.model_validate(
        {
            "sandboxId": "sbx-001",
            "state": "Running",
            "backendType": backend,
            "backendIdentifiers": {},
        }
    )
    monkeypatch.setattr(service, "get_sandbox_diagnostic_context", Mock(return_value=context))
    monkeypatch.setattr(service, "get_sandbox_logs", Mock(return_value="sample log line"))
    monkeypatch.setattr(service, "get_sandbox_events", Mock(return_value="sample event line"))
    monkeypatch.setattr(diagnostics, "sandbox_service", service)

    seen_scopes: set[tuple[str, str]] = set()
    for raw_url in _extract_diagnostics_urls():
        parsed = urlsplit(raw_url.replace("<sandbox-id>", "sbx-001"))
        target = parsed.path if not parsed.query else f"{parsed.path}?{parsed.query}"
        response = client.get(target, headers=auth_headers)
        assert response.status_code == 200, (
            f"{target} returned {response.status_code}: {response.text}"
        )
        assert response.headers["content-type"].startswith("application/json")
        payload = response.json()
        if "scope" in payload:
            seen_scopes.add((payload["kind"], payload["scope"]))
            if payload["scope"] == "all":
                assert payload["warnings"]

    # Keep both the initial and aggregate examples for each command.
    assert {
        ("logs", "container"),
        ("events", "runtime"),
        ("logs", "all"),
        ("events", "all"),
    } <= seen_scopes
